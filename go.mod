module github.com/jchigg2000-git/air-traffic

go 1.27

// The stdlib security fixes govulncheck flagged (net/url quadratic resolvePath,
// html/template JS-regexp context, crypto/tls post-handshake message limit,
// net/http http2 ReadHeaderTimeout) landed in go1.26.6 and are in the 1.27 line.
// Pinned to go1.27.5, the current 1.27-line release, so a go command older
// than that switches to it (GOTOOLCHAIN=auto, the default) rather than build
// with what is on the laptop.
// The Dockerfile's golang:1.27-alpine image sets GOTOOLCHAIN=local, so the
// image build does not switch: it uses the image's own Go (go1.27.5 on
// 2026-12-15), and the floating 1.27 tag is what keeps it patched.
// go1.27.5 clears the reachable net/http, net/http/internal/http2 and
// encoding/json fixes govulncheck flagged against go1.27.3 (GO-2026-6859,
// -7038, -7049, -7051, -7052).
toolchain go1.27.5
