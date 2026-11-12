# Strict single-hop plugin HTTP

`host.http.do_once` uses the existing HTTP request/response JSON contract and
returns the current upstream response without following `Location`. The host
sets `disable_redirects` itself; plugins should use this named capability rather
than depend on older hosts understanding a new optional field. Older hosts reject
the unknown method before dispatch. The native C ABI remains unchanged.

The callback retains operation cancellation, plugin ownership checks, selected
credential binding, and request > credential > global proxy selection. A shallow
copy of the managed HTTP client applies `ErrUseLastResponse` without mutating
shared transport, wire-profile, or proxy settings. Arbitrary bound clients that
do not guarantee this policy are rejected before sending a request.

FreeTier MiniMax uses this capability to inspect and validate each redirect
before sending another request. Publish the host commit first, verify its live
revision, and only then load a plugin requiring this capability. Ordinary
`host.http.do` and streaming callbacks retain their existing redirect behavior.

Regression tests: `internal/pluginhost/http_once_test.go` covers the real JSON
callback, ordinary and wire-profile transports, three-level proxy precedence,
selected-credential ownership, and pre-dispatch rejection of unmanaged clients.
