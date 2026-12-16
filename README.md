# tlswrapper

[![MIT License](https://img.shields.io/github/license/hexian000/tlswrapper)](https://github.com/hexian000/tlswrapper/blob/master/LICENSE)
[![Build](https://github.com/hexian000/tlswrapper/actions/workflows/build.yaml/badge.svg)](https://github.com/hexian000/tlswrapper/actions/workflows/build.yaml)
[![Lint](https://github.com/hexian000/tlswrapper/actions/workflows/lint.yaml/badge.svg?branch=master)](https://github.com/hexian000/tlswrapper/actions/workflows/lint.yaml)
[![Downloads](https://img.shields.io/github/downloads/hexian000/tlswrapper/total.svg)](https://github.com/hexian000/tlswrapper/releases)
[![Release](https://img.shields.io/github/release/hexian000/tlswrapper.svg?style=flat)](https://github.com/hexian000/tlswrapper/releases)

Wrap TCP-based services with multiplexed mutual TLS tunnels over TCP or QUIC.

- [Features](#features)
- [Protocol Stack](#protocol-stack)
- [UDP Relay](#udp-relay)
- [Authentication Model](#authentication-model)
- [Quick Start](#quick-start)
  - [Generating Key Pairs](#generating-key-pairs)
  - [Creating Config Files](#creating-config-files)
  - [Starting](#starting)
- [Building or Installing from Source](#building-or-installing-from-source)
- [Credits](#credits)

## Features

- **Multiplexed**: Multiple TCP streams share a single long-lived transport connection.
- **Bidirectional Forwarding**: Each peer can expose local services and reach remote services over the same underlying connection.
- **Best-effort UDP Relay**: Opt into the bilateral `lossymux` extension to forward UDP beside the existing TCP listeners, with bounded queues and visible drops.
- **Pluggable Transport**: Choose between `h2mux` (gRPC over TCP+TLS, default) and `h3mux` (QUIC+TLS) via the `mux_protocol` config key.
- **mTLS 1.3 Security**: Protect traffic with [mutual authenticated TLS](https://en.wikipedia.org/wiki/Mutual_authentication#mTLS), or run in plaintext on trusted links (h2mux only).
- **Built-in Certificate Tool**: Generate RSA, ECDSA, or Ed25519 key pairs, either self-signed or signed by an existing key pair.
- **Certificate Allowlist**: Authorize exact peer certificates or any certificates signed by an authorized issuer. System CAs are never consulted.
- **Named Peer Routing**: Map peer identities to config-driven mux dial targets and local listen addresses.
- **Automatic Recovery**: Config-driven tunnels can redial mux_connect targets with backoff on disconnect.
- **Hot Reloading**: Apply updated configuration at runtime via SIGHUP or the HTTP management API without restarting the process.
- **Tunable Limits**: Configure keepalive, timeouts, flow-control windows, session and stream limits, backlog, and connection throttling.
- **Observability**: Expose health checks, human-readable stats, Prometheus metrics, and recent events through the optional HTTP management API.
- **systemd Integration**: Sends sd_notify Ready, Reloading, and Stopping state notifications when managed by systemd.

At runtime, tlswrapper maintains two tunnel lifecycles: config-driven tunnels loaded from configuration, and inbound ephemeral tunnels created for accepted mux connections. The latter are removed as soon as the underlying mux connection closes.

```
       Trusted      |     Untrusted    |     Trusted
+--------+    +------------+    +------------+    +--------+
| Client |-n->|            |    |            |-n->| Server |
+--------+    |            |    |            |    +--------+
              | tlswrapper |-1->| tlswrapper |
+--------+    |            |    |            |    +--------+
| Server |<-n-|            |    |            |<-n-| Client |
+--------+    +------------+    +------------+    +--------+
```

## Protocol Stack

**h2mux** (default, `"mux_protocol": "h2mux"`):
```
+-------------------------------+
|          TCP streams          |
+-------------------------------+
|   gRPC / HTTP/2 multiplexing  |
+-------------------------------+
|   mutual TLS 1.3 (optional)   |
+-------------------------------+
|  TCP/IP (untrusted network)   |
+-------------------------------+
```

**h3mux** (`"mux_protocol": "h3mux"`):
```
+-------------------------------+
|          TCP streams          |
+-------------------------------+
|    QUIC stream multiplexing   |
+-------------------------------+
| mutual TLS 1.3 (QUIC-native)  |
+-------------------------------+
|  UDP/IP (untrusted network)   |
+-------------------------------+
```

h3mux requires TLS to be configured and uses UDP on the untrusted side. It may perform better on high-latency or lossy links.

## UDP Relay

Enable `mux.lossymux` on **both peers**:

```json
{
    "mux": {
        "lossymux": {
            "enabled": true,
            "idle_timeout": 60,
            "queue": 64
        }
    }
}
```

This object shares multiplexd's configuration subset: `enabled` defaults to
`false`, `idle_timeout` is 1–86400 seconds (default 60), and `queue` is 1–65535
(default 64). Out-of-range values are rejected. tlswrapper retains its own
configuration MIME type and wire protocols; it does not connect to multiplexd.

Each peer offers the optional extension in its hello's `extensions` namespace.
Lossymux activates only when **both** hellos offer `lossymux: true`; missing or
false means TCP-only operation. Existing peers that do not know the extension
continue to forward TCP. h2mux uses protobuf hello extensions, and h3mux uses
`"extensions": {"lossymux": true}` in its JSON hello.

When enabled, a UDP socket is bound beside each `listen` and `identity.listen`
TCP listener, on its actual host and port (including when the configured port
is zero). UDP follows the same tunnel selection as TCP. Each client address:port
is pinned to one session, and the remote peer forwards its flow to `connect`
over UDP. Replies use the originating listener's socket. Flows expire after
`idle_timeout` seconds without a packet in either direction and end on reconnect.

Delivery is best effort. Full queues, unavailable sessions, oversized packets,
and local relay errors drop packets without retry. Traffic arriving while a
tunnel is offline requests demand redial, including with `no_redial`, and drops
the triggering packet. `queue` bounds each application send/receive queue;
transport and kernel buffers are additional.

- **h2mux:** one dedicated bidirectional gRPC datagram RPC per negotiated session,
  separate from the control RPC and TCP stream RPCs. The protocol accepts payloads
  up to 65535 bytes; local UDP limits still apply. TCP retransmission and HTTP/2
  flow control remain in effect.
- **h3mux:** native QUIC DATAGRAMs, with no fragmentation or reliable fallback.
  The payload plus a three-byte lossymux header must fit the current QUIC packet
  size. Oversized packets are dropped; lost QUIC datagrams are not retransmitted.

Reload reconciles UDP listeners immediately and applies queue/flow timeout changes
live. Existing sessions keep their negotiated extension until reconnect. As with
other tlswrapper reloads, they become stale and reconnect after TCP streams and
UDP flows drain. Removed UDP listeners retain their socket for existing replies
until those flows finish. Startup UDP bind errors fail startup; reload bind
errors are reported and can be retried without interrupting TCP listeners.

`/stats` reports datagrams, payload bytes, drops, and active flows. `/metrics`
exposes `tlswrapper_datagrams_total`, `tlswrapper_datagram_bytes_total`,
`tlswrapper_datagrams_dropped_total`, and `tlswrapper_udp_flows`, plus their
`tlswrapper_session_*` counterparts by identity. Counters survive reconnects.
Sent means handed to the transport; drop counters cover locally observed drops,
not network or QUIC-internal losses.

## Authentication Model

When TLS is enabled, tlswrapper uses mutual TLS: each peer presents an X.509 certificate and proves possession of the corresponding PKCS #8 private key during the handshake.

Trust is configured through `authcerts`. Each entry can be either:

- A specific peer certificate, for direct certificate pinning.
- A signing certificate, to trust any peer certificate issued by that signer.

Set `"system_trust": true` inside `tls` to also trust the operating system's roots, using the same option as multiplexd. It defaults to `false`. With it enabled, `authcerts` may be omitted or empty. On Unix, Go's system root loader honors `SSL_CERT_FILE` and `SSL_CERT_DIR`.

The TLS handshake and certificate verification are delegated to Go's [crypto/tls](https://pkg.go.dev/crypto/tls) implementation. Both inbound and outbound peers must present a certificate that validates against the configured trust pool. Outbound verification also checks the configured server name. Enabling system trust does not replace the local certificate/key or the checks required by `identity.verify`. Failure to load system roots is reported as a TLS configuration error.

If the `tls` section is omitted, tlswrapper runs in plaintext mode and does not provide certificate-based peer authentication. Use that mode only on links you already trust.

## Quick Start

### Generating Key Pairs

```sh
# generate self-signed certificates (default: RSA-4096)
./tlswrapper -gencerts client,server
# client-cert.pem, client-key.pem, server-cert.pem, server-key.pem

# set the SNI value embedded in the certificate subject/SAN
./tlswrapper -gencerts server -sni myserver.example.com

# generate a self-signed CA key pair
./tlswrapper -gencerts ca -sni ca.example.com
# ca-cert.pem, ca-key.pem

# sign a peer certificate with that CA key pair
./tlswrapper -gencerts peer -sign ca -sni peer.example.com
```

When `-sni` is omitted it defaults to `example.com`; override it for real deployments. The `-sni` flag only affects certificate generation: at runtime, the SNI sent on outbound TLS handshakes comes from the `"sni"` key in the config `tls` section (also defaulting to `example.com`), and must match a name the peer certificate is valid for.

`-keytype` accepts `rsa` (default), `ecdsa`, or `ed25519`. `-keysize` sets the key size (RSA: bits, ECDSA: 224/256/384/521); `0` selects a safe default for the chosen type.

Adding `ca-cert.pem` to `"authcerts"` allows peer certificates signed by that CA.

Generated self-signed certificates include critical `keyUsage` for digital signatures, certificate signing, and CRL signing, so they can serve as both CAs and TLS peers. Certificates issued with `-sign` omit `keyUsage` and retain the client/server extended key usages. Existing certificate files must be regenerated to receive these extensions.

### Creating Config Files

**Connection Graph**

`http client -> tlswrapper client -> tlswrapper server -> http server`

**server.json**

```json
{
    "mux_listen": "0.0.0.0:38000",
    "connect": "127.0.0.1:80",
    "tls": {
        "cert": "@server-cert.pem",
        "key": "@server-key.pem",
        "authcerts": [
            "@client-cert.pem"
        ]
    },
    "identity": {
        "claim": "server"
    }
}
```

**client.json**

```json
{
    "tls": {
        "cert": "@client-cert.pem",
        "key": "@client-key.pem",
        "authcerts": [
            "@server-cert.pem"
        ]
    },
    "identity": {
        "claim": "client",
        "mux_connect": [
            "example.com:38000"
        ],
        "listen": {
            "server": "127.0.0.1:8080"
        }
    }
}
```

To use QUIC instead of TCP, add `"mux_protocol": "h3mux"` to both config files and point the addresses in `mux_listen` / `mux_connect` to a port reachable over UDP.

For complex cases, see the [full example](https://github.com/hexian000/tlswrapper/wiki/Configuration-Example).

For field descriptions, defaults, and the complete configuration format, see [schema.json](v4/config/schema.json).

### Starting

```sh
./tlswrapper -c server.json

./tlswrapper -c client.json
```

## Building or Installing from Source

```sh
# clone the source code
git clone https://github.com/hexian000/tlswrapper.git
cd tlswrapper
# build a debug binary
./m.sh d

# or install the latest development version
go install github.com/hexian000/tlswrapper/v4/cmd/tlswrapper@master
```

## Credits

- [go](https://github.com/golang/go)
- [gosnippets](https://github.com/hexian000/gosnippets)
- [Prometheus client_golang](https://github.com/prometheus/client_golang)
- [grpc-go](https://github.com/grpc/grpc-go)
- [protobuf-go](https://github.com/protocolbuffers/protobuf-go)
- [quic-go](https://github.com/quic-go/quic-go)
