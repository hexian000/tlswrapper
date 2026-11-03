#!/usr/bin/env python3

"""Analyze the on-disk size composition of a Go build and write a Markdown report.

Reads the newest executable in build/ (by default) and attributes symbol sizes to
packages/modules. Each symbol is mapped to its real ELF section by address, so
zero-filled BSS (e.g. crypto/internal/fips140/drbg.memory, a 32 MiB reservation
that occupies no file bytes) is correctly separated from on-disk content. Section
sizes give the authoritative file layout, including removable DWARF debug info.

Requires `go` and `readelf` (binutils) in PATH; runs on CPython 3.11+.
"""

from __future__ import annotations

import argparse
import bisect
import re
import shutil
import stat
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Callable, Dict, List, Optional, Sequence


SCRIPT_DIR = Path(__file__).resolve().parent
DEFAULT_BUILD_DIR = SCRIPT_DIR.parent / "build"
DEFAULT_OUTPUT = DEFAULT_BUILD_DIR / "codesize.md"

# Vendored copies share their upstream's code; collapse the prefix when grouping.
VENDOR_PREFIX = "vendor/"
# Module hosts whose first three path segments identify the module.
MODULE_HOSTS = ("github.com", "google.golang.org", "golang.org", "gopkg.in")
# Categories tracked per package; only the first three count as on-disk bytes.
CATEGORIES = ("text", "rodata", "data", "bss")
# Fallback nm type letter -> category, used only when a symbol has no address.
TYPE_CATEGORY = {"T": "text", "R": "rodata", "D": "data", "B": "bss"}


@dataclass
class ElfSection:
    name: str
    addr: int
    size: int
    is_nobits: bool  # NOBITS sections (.bss/.noptrbss) occupy no file space


@dataclass
class Symbol:
    addr: Optional[int]
    size: int
    nm_type: str
    name: str


@dataclass
class PackageStat:
    name: str
    text: int = 0
    rodata: int = 0
    data: int = 0
    bss: int = 0

    @property
    def on_disk(self) -> int:
        return self.text + self.rodata + self.data


def log(message: str) -> None:
    print(message, file=sys.stderr)


def ensure_tool(name: str) -> str:
    path = shutil.which(name)
    if path is None:
        log(f"error: required tool not found in PATH: {name}")
        raise SystemExit(1)
    return path


def is_executable_file(path: Path) -> bool:
    return path.is_file() and bool(path.stat().st_mode & stat.S_IXUSR)


def find_newest_binary(build_dir: Path) -> Path:
    if not build_dir.is_dir():
        log(f"error: build directory not found: {build_dir}")
        raise SystemExit(1)
    candidates = [p for p in build_dir.iterdir() if is_executable_file(p)]
    if not candidates:
        log(f"error: no executable found in {build_dir}")
        raise SystemExit(1)
    return max(candidates, key=lambda p: p.stat().st_mtime)


def run(cmd: Sequence[str]) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        cmd, check=False, text=True,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
    )


def read_sections(readelf: str, binary: Path) -> List[ElfSection]:
    proc = run([readelf, "-SW", str(binary)])
    if proc.returncode != 0:
        log(proc.stderr.strip())
        log("error: `readelf -SW` failed")
        raise SystemExit(1)
    sections: List[ElfSection] = []
    # Lines look like: "  [ 3] .text PROGBITS 0000...401000 001000 67ad11 00 AX 0 0 64"
    pattern = re.compile(
        r"^\s*\[\s*\d+\]\s+(\S+)\s+(\S+)\s+([0-9a-fA-F]+)\s+[0-9a-fA-F]+\s+([0-9a-fA-F]+)"
    )
    for line in proc.stdout.splitlines():
        m = pattern.match(line)
        if not m:
            continue
        name, sec_type, addr_hex, size_hex = m.groups()
        addr = int(addr_hex, 16)
        size = int(size_hex, 16)
        if addr == 0 or size == 0:
            continue  # non-allocated sections (debug, symtab) have addr 0
        sections.append(
            ElfSection(name=name, addr=addr, size=size, is_nobits=(sec_type == "NOBITS"))
        )
    return sections


def all_sections(readelf: str, binary: Path) -> List[ElfSection]:
    """Every section with a nonzero size, including non-allocated debug sections."""
    proc = run([readelf, "-SW", str(binary)])
    pattern = re.compile(
        r"^\s*\[\s*\d+\]\s+(\S+)\s+(\S+)\s+([0-9a-fA-F]+)\s+[0-9a-fA-F]+\s+([0-9a-fA-F]+)"
    )
    out: List[ElfSection] = []
    for line in proc.stdout.splitlines():
        m = pattern.match(line)
        if not m:
            continue
        name, sec_type, addr_hex, size_hex = m.groups()
        size = int(size_hex, 16)
        if size == 0 or not name.startswith("."):
            continue
        out.append(
            ElfSection(name=name, addr=int(addr_hex, 16), size=size,
                       is_nobits=(sec_type == "NOBITS"))
        )
    return out


def make_section_classifier(sections: List[ElfSection]) -> Callable[[int], Optional[ElfSection]]:
    ordered = sorted(sections, key=lambda s: s.addr)
    starts = [s.addr for s in ordered]

    def classify(addr: int) -> Optional[ElfSection]:
        i = bisect.bisect_right(starts, addr) - 1
        if i < 0:
            return None
        sec = ordered[i]
        if sec.addr <= addr < sec.addr + sec.size:
            return sec
        return None

    return classify


def category_of_section(sec: ElfSection) -> str:
    if sec.is_nobits:
        return "bss"
    if sec.name == ".text":
        return "text"
    if sec.name in (".rodata", ".gopclntab", ".typelink", ".itablink", ".gosymtab"):
        return "rodata"
    return "data"


def read_symbols(go: str, binary: Path) -> List[Symbol]:
    proc = run([go, "tool", "nm", "-size", str(binary)])
    if proc.returncode != 0:
        log(proc.stderr.strip())
        log("error: `go tool nm` failed")
        raise SystemExit(1)
    symbols: List[Symbol] = []
    for line in proc.stdout.splitlines():
        parts = line.split(None, 3)
        # Format: `addr size type name`, or `size type name` when no address.
        if len(parts) == 4 and re.fullmatch(r"[0-9a-fA-F]+", parts[0]) and parts[1].isdigit():
            symbols.append(Symbol(int(parts[0], 16), int(parts[1]), parts[2], parts[3].strip()))
        elif len(parts) >= 3 and parts[0].isdigit():
            symbols.append(Symbol(None, int(parts[0]), parts[1], parts[2].strip()))
    return symbols


def package_of(symbol_name: str) -> str:
    """Best-effort package name for a Go symbol."""
    if symbol_name.startswith(("go:", "type:", "gclocals", "$")):
        return "[compiler/runtime metadata]"
    name = symbol_name.split("(", 1)[0]
    if name.startswith(VENDOR_PREFIX):
        name = name[len(VENDOR_PREFIX):]
    slash = name.rfind("/")
    tail = name[slash + 1:]
    dot = tail.find(".")
    if dot < 0:
        return "[assembly/other]"
    return name[: slash + 1] + tail[:dot]


def module_of(package: str) -> str:
    if package.startswith("["):
        return package
    segments = package.split("/")
    if segments[0] in MODULE_HOSTS:
        return "/".join(segments[:3])
    return segments[0]  # standard library top-level


def aggregate(
    symbols: Sequence[Symbol],
    key: Callable[[Symbol], str],
    classify: Callable[[int], Optional[ElfSection]],
) -> Dict[str, PackageStat]:
    stats: Dict[str, PackageStat] = {}
    for sym in symbols:
        category: Optional[str] = None
        if sym.addr is not None:
            sec = classify(sym.addr)
            if sec is not None:
                category = category_of_section(sec)
        if category is None:  # no address or unmapped: fall back to nm type
            category = TYPE_CATEGORY.get(sym.nm_type.upper())
        if category not in CATEGORIES:
            continue
        name = key(sym)
        stat_ = stats.get(name) or stats.setdefault(name, PackageStat(name=name))
        setattr(stat_, category, getattr(stat_, category) + sym.size)
    return stats


def fmt_bytes(n: int) -> str:
    if n >= 1 << 20:
        return f"{n / (1 << 20):.2f} MiB"
    if n >= 1 << 10:
        return f"{n / (1 << 10):.1f} KiB"
    return f"{n} B"


def render_table(stats: Dict[str, PackageStat], total: int) -> List[str]:
    rows = sorted(stats.values(), key=lambda s: s.on_disk, reverse=True)
    lines = ["| On-disk | % | Code (text) | Module/Package |", "|--:|--:|--:|---|"]
    for s in rows:
        pct = (s.on_disk / total * 100) if total else 0.0
        lines.append(f"| {fmt_bytes(s.on_disk)} | {pct:.1f}% | {fmt_bytes(s.text)} | `{s.name}` |")
    return lines


def render_symbol_table(
    symbols: Sequence[Symbol],
    classify: Callable[[int], Optional[ElfSection]],
    total: int,
) -> List[str]:
    @dataclass
    class SymRow:
        size: int
        category: str

    # Aggregate by symbol name (local symbols may repeat); track on-disk vs bss.
    rows: Dict[str, SymRow] = {}
    for sym in symbols:
        category: Optional[str] = None
        if sym.addr is not None:
            sec = classify(sym.addr)
            if sec is not None:
                category = category_of_section(sec)
        if category is None:
            category = TYPE_CATEGORY.get(sym.nm_type.upper())
        if category not in CATEGORIES:
            continue
        row = rows.get(sym.name)
        if row is None:
            rows[sym.name] = SymRow(size=sym.size, category=category)
        else:
            row.size += sym.size
    ordered = sorted(rows.items(), key=lambda kv: kv[1].size, reverse=True)
    lines = ["| Size | % on-disk | Category | Symbol |", "|--:|--:|---|---|"]
    for name, row in ordered:
        if row.category == "bss":
            pct = "—"
        else:
            pct = f"{(row.size / total * 100) if total else 0.0:.2f}%"
        lines.append(f"| {fmt_bytes(row.size)} | {pct} | {row.category} | `{name}` |")
    return lines


DEBUG_PREFIX = ".debug_"
SECTION_NOTES = {
    ".gopclntab": "PC→line tables (runtime)",
    ".bss": "zero-filled, **not on disk**",
    ".noptrbss": "zero-filled, **not on disk**",
}


def render_report(
    binary: Path, file_size: int, symbols: Sequence[Symbol],
    sections: Sequence[ElfSection], classify: Callable[[int], Optional[ElfSection]],
) -> str:
    pkg_stats = aggregate(symbols, lambda s: package_of(s.name), classify)
    mod_stats = aggregate(symbols, lambda s: module_of(package_of(s.name)), classify)

    on_disk = sum(s.on_disk for s in pkg_stats.values())
    bss = sum(s.bss for s in pkg_stats.values())
    text_total = sum(s.text for s in pkg_stats.values())

    out: List[str] = []
    out.append("# Build size composition")
    out.append("")
    out.append(f"- Binary: `{binary}`")
    out.append(f"- File size: **{fmt_bytes(file_size)}** ({file_size:,} bytes)")
    out.append(
        f"- Symbolized on-disk: {fmt_bytes(on_disk)}; "
        f"zero-filled BSS (not on disk): {fmt_bytes(bss)}"
    )
    out.append("")
    out.append(
        "> Symbols are mapped to their ELF section by address. BSS bytes are "
        "excluded from the percentages below: they are zero-filled at load time "
        "and occupy no space in the file."
    )
    out.append("")

    out.append("## Contents")
    out.append("")
    out.append("- [ELF sections (authoritative file layout)](#elf-sections-authoritative-file-layout)")
    out.append("- [By module / dependency](#by-module--dependency)")
    out.append("- [By package](#by-package)")
    out.append("- [By symbol](#by-symbol)")
    out.append("")

    out.append("## ELF sections (authoritative file layout)")
    out.append("")
    out.append("| Size | Section | Notes |")
    out.append("|--:|---|---|")
    debug_total = 0
    for sec in sorted(sections, key=lambda s: s.size, reverse=True):
        note = SECTION_NOTES.get(sec.name, "")
        if sec.name.startswith(DEBUG_PREFIX):
            note = "DWARF, removable via `-w`"
            debug_total += sec.size
        out.append(f"| {fmt_bytes(sec.size)} | `{sec.name}` | {note} |")
    out.append("")
    if debug_total:
        out.append(
            f"DWARF debug sections total **{fmt_bytes(debug_total)}** — a release "
            "build (`-s -w`, e.g. `./m.sh r`) removes them."
        )
        out.append("")

    out.append("## By module / dependency")
    out.append("")
    out.extend(render_table(mod_stats, on_disk))
    out.append("")

    out.append("## By package")
    out.append("")
    out.extend(render_table(pkg_stats, on_disk))
    out.append("")

    out.append(f"Total code (text) across all packages: **{fmt_bytes(text_total)}**.")
    out.append("")

    out.append("## By symbol")
    out.append("")
    out.append("Every symbol, sorted by size (BSS shown with size but no on-disk %).")
    out.append("")
    out.extend(render_symbol_table(symbols, classify, on_disk))
    out.append("")
    return "\n".join(out)


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Analyze the size composition of a Go build artifact."
    )
    parser.add_argument(
        "binary", nargs="?",
        help="Path to the executable. Defaults to the newest one in the build dir.",
    )
    parser.add_argument(
        "--build-dir", default=str(DEFAULT_BUILD_DIR),
        help="Directory to search for the newest executable (default: ./build).",
    )
    parser.add_argument(
        "--output", "-o", default=str(DEFAULT_OUTPUT),
        help="Markdown report path (default: build/codesize.md).",
    )
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = parse_args(argv)
    go = ensure_tool("go")
    readelf = ensure_tool("readelf")

    if args.binary:
        binary = Path(args.binary).resolve()
        if not is_executable_file(binary):
            log(f"error: not an executable file: {binary}")
            return 1
    else:
        binary = find_newest_binary(Path(args.build_dir).resolve())
    log(f"analyzing {binary}")

    file_size = binary.stat().st_size
    alloc_sections = read_sections(readelf, binary)  # for address->section mapping
    classify = make_section_classifier(alloc_sections)
    report_sections = all_sections(readelf, binary)  # includes debug sections
    symbols = read_symbols(go, binary)

    report = render_report(binary, file_size, symbols, report_sections, classify)

    output = Path(args.output).resolve()
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(report, encoding="utf-8")
    log(f"wrote {output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
