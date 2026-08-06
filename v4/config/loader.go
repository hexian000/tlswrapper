// tlswrapper (c) 2021-2026 He Xian <hexian000@outlook.com>
// This code is licensed under MIT license (see LICENSE for details)

package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/hexian000/gosnippets/slog"
)

// UnmarshalJSON retains omission defaults while rejecting null for the typed
// extension fields, just as the shared JSON schema does.
func (l *LossyMux) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return fmt.Errorf("mux.lossymux must be an object")
	}
	for _, key := range []string{"enabled", "idle_timeout", "queue"} {
		if raw, ok := fields[key]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("mux.lossymux.%s must not be null", key)
		}
	}
	type plain LossyMux
	next := plain(*l)
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	*l = LossyMux(next)
	return nil
}

// loadPEM resolves "@path" PEM references used by TLS fields.
func loadPEM(s string) (string, error) {
	if fileName, ok := strings.CutPrefix(s, "@"); ok {
		certPEM, err := os.ReadFile(fileName)
		if err != nil {
			return "", err
		}
		return string(certPEM), nil
	}
	return s, nil
}

// load resolves any "@path" references in the TLS section.
func (t *TLS) load() error {
	certPEM, err := loadPEM(t.Certificate)
	if err != nil {
		return err
	}
	t.Certificate = certPEM
	keyPEM, err := loadPEM(t.PrivateKey)
	if err != nil {
		return err
	}
	t.PrivateKey = keyPEM
	for i, cert := range t.AuthCerts {
		certPEM, err := loadPEM(cert)
		if err != nil {
			return err
		}
		t.AuthCerts[i] = certPEM
	}
	return nil
}

func clampInt(v *int, min, max int) {
	if *v < min {
		*v = min
	} else if *v > max {
		*v = max
	}
}

func (cfg *File) load() error {
	if cfg.TLS != nil {
		if err := cfg.TLS.load(); err != nil {
			return err
		}
	}
	return nil
}

// Load decodes, validates, and normalizes one config snapshot.
func Load(b []byte) (*File, error) {
	cfg := Default
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	if err := cfg.load(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.SetLogger(slog.Default()); err != nil {
		return nil, err
	}
	slog.Default().SetLevel(cfg.LogLevel)
	return &cfg, nil
}

// LoadFile reads path and delegates to Load.
func LoadFile(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Load(b)
}

// LoadReader reads all bytes from r and delegates to Load.
func LoadReader(r io.Reader) (*File, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return Load(b)
}

func checkType(s string) error {
	mediatype, params, err := mime.ParseMediaType(s)
	if err != nil {
		return fmt.Errorf("invalid config type: %q", s)
	}
	if mediatype != mimeType {
		return fmt.Errorf("invalid config type: %q", s)
	}
	version, ok := params["version"]
	if !ok {
		return fmt.Errorf("invalid config type: %q", s)
	}
	if version != mimeVersion {
		return fmt.Errorf("incompatible config version: %q", version)
	}
	return nil
}

// parseMaxStartups parses the "start:rate:full" throttle string
func parseMaxStartups(s string) (start, rate, full int, err error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 {
		err = fmt.Errorf("invalid format %q, expected start:rate:full", s)
		return
	}
	start, err = strconv.Atoi(parts[0])
	if err != nil || start < 1 {
		err = fmt.Errorf("start must be a positive integer, got %q", parts[0])
		return
	}
	rate, err = strconv.Atoi(parts[1])
	if err != nil || rate < 0 || rate > 100 {
		err = fmt.Errorf("rate must be 0-100, got %q", parts[1])
		return
	}
	full, err = strconv.Atoi(parts[2])
	if err != nil || full < start {
		err = fmt.Errorf("full must be >= start, got %q", parts[2])
		return
	}
	return
}

// ParsedMaxStartups parses MaxStartups, or returns zeros when it is empty.
func (c *File) ParsedMaxStartups() (start, rate, full int) {
	if c.MaxStartups == "" {
		return
	}
	start, rate, full, _ = parseMaxStartups(c.MaxStartups)
	return
}

// isLoopbackHost reports whether host (a bare hostname or IP, no port) is
// known to be loopback. IP literals are checked directly and "localhost" is
// accepted by convention; other hostnames are treated as non-loopback rather
// than resolved, so config loading never blocks on DNS.
func isLoopbackHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

// Validate checks declared values and clamps tunables into supported ranges.
func (c *File) Validate() error {
	if c.Mux.LossyMux.IdleTimeout < 1 || c.Mux.LossyMux.IdleTimeout > 86400 {
		return fmt.Errorf("mux.lossymux.idle_timeout must be in [1, 86400]")
	}
	if c.Mux.LossyMux.Queue < 1 || c.Mux.LossyMux.Queue > 65535 {
		return fmt.Errorf("mux.lossymux.queue must be in [1, 65535]")
	}
	if err := checkType(c.Type); err != nil {
		return err
	}
	if c.MuxProtocol == "h3mux" && c.TLS == nil {
		return fmt.Errorf("h3mux requires TLS to be configured")
	}
	if c.Identity.Verify && c.TLS == nil {
		return fmt.Errorf("identity.verify requires TLS to be configured")
	}
	if c.MaxStartups != "" {
		if _, _, _, err := parseMaxStartups(c.MaxStartups); err != nil {
			return fmt.Errorf("max_startups: %w", err)
		}
	}
	// clamp limits (negative values would break downstream consumers,
	// e.g. make(chan, n) panics and uint32 conversions wrap around)
	clampInt(&c.MaxSessions, 0, math.MaxInt32)
	clampInt(&c.Mux.MaxStreams, 0, math.MaxInt32)
	clampInt(&c.Mux.MaxHalfOpen, 0, math.MaxInt32)
	// clamp timing fields
	clampInt(&c.Mux.PingTimeout, 10, 86400)
	clampInt(&c.Mux.KeepAlive, 10, 86400)
	clampInt(&c.Mux.SendTimeout, 10, 86400)
	clampInt(&c.Mux.ConnectTimeout, 10, 86400)
	if c.Mux.IdleTimeout != 0 {
		clampInt(&c.Mux.IdleTimeout, 10, 86400)
	}
	if c.Mux.SessionWindow != 0 {
		clampInt(&c.Mux.SessionWindow, 65535, math.MaxInt32)
	}
	if c.Mux.StreamWindow != 0 {
		clampInt(&c.Mux.StreamWindow, 65535, math.MaxInt32)
	}
	if c.Mux.TCP.ReadBuffer != 0 {
		clampInt(&c.Mux.TCP.ReadBuffer, 1, math.MaxInt32)
	}
	if c.Mux.TCP.WriteBuffer != 0 {
		clampInt(&c.Mux.TCP.WriteBuffer, 1, math.MaxInt32)
	}
	clampInt(&c.Mux.TCP.Backlog, 1, 4096)
	if c.TCP.ReadBuffer != 0 {
		clampInt(&c.TCP.ReadBuffer, 1, math.MaxInt32)
	}
	if c.TCP.WriteBuffer != 0 {
		clampInt(&c.TCP.WriteBuffer, 1, math.MaxInt32)
	}
	clampInt(&c.TCP.Backlog, 1, 4096)
	// Warn when APIListen is bound to a non-loopback address; the API has no
	// authentication and exposes config reload, GC triggers, and goroutine stacks.
	if c.APIListen != "" {
		if host, _, err := net.SplitHostPort(c.APIListen); err == nil {
			if !isLoopbackHost(host) {
				slog.Warningf("api_listen %q is not a loopback address; the API endpoint has no authentication", c.APIListen)
			}
		}
	}
	return nil
}

// Clone deep-copies the configuration.
func (cfg *File) Clone() (*File, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	c := &File{}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	return c, nil
}

// Dump returns the fully loaded config as indented JSON.
func (cfg *File) Dump() ([]byte, error) {
	c, err := cfg.Clone()
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(c, "", "  ")
}
