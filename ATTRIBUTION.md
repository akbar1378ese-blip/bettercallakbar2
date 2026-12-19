# Third-party attribution

## BackPack

The in-panel reverse tunnel feature added in v1.9.12 (under `tunnel/` and
`web/service/tunnel*.go`) was inspired by and written with reference to
**BackPack** by Amin Mohammadi (AminMGMT):

- Project: https://github.com/AminMGMT/BackPack
- License: GNU Affero General Public License v3.0 (AGPL-3.0)

This fork does **not** include BackPack's source code, name or logo. The tunnel
engine is an independent Go implementation for this panel with its own wire
protocol (HMAC-SHA256 connection proof against a per-connection nonce, pinned
SHA-256 certificate fingerprint for TLS transports, pooled data connections and
a control channel). It supports TCP, TCP-Mux, WebSocket, WebSocket over TLS and
UDP (KCP) transports with BackPack-style port mappings; it does not implement
KCP-over-UDP obfuscation modes, QUIC/PCK, xDi or IP-spoof features.

BackPack is licensed under AGPL-3.0, which is compatible with this repository's
GPL-3.0 license for the purpose of combining and distributing the work under
GPL-3.0. No BackPack branding is used for this fork or for this feature.
