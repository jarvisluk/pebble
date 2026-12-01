package protocol

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestNormalizeProtocolAndParseClientMeta(t *testing.T) {
	t.Parallel()
	if got := NormalizeProtocol(0); got != 1 {
		t.Fatalf("NormalizeProtocol(0) = %d, want 1", got)
	}
	if got := NormalizeProtocol(-3); got != 1 {
		t.Fatalf("NormalizeProtocol(-3) = %d, want 1", got)
	}
	if got := NormalizeProtocol(2); got != 2 {
		t.Fatalf("NormalizeProtocol(2) = %d, want 2", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/bots", nil)
	if meta := ParseClientMeta(req); meta.ProtocolVersion != 1 || meta.Declared {
		t.Fatalf("expected legacy default protocol 1 (declared=false), got %+v", meta)
	}

	req.Header.Set(HeaderProtocol, "2")
	req.Header.Set(HeaderClient, "apple")
	req.Header.Set(HeaderVersion, "1.0.0")
	meta := ParseClientMeta(req)
	if meta.ProtocolVersion != 2 || !meta.Declared || meta.Client != "apple" || meta.Version != "1.0.0" {
		t.Fatalf("unexpected parsed meta: %+v", meta)
	}

	qReq := httptest.NewRequest(http.MethodGet, "/api/desktop/stream/ws?proto=2", nil)
	if qMeta := ParseClientMeta(qReq); qMeta.ProtocolVersion != 2 || !qMeta.Declared {
		t.Fatalf("expected query proto=2 (declared=true), got %+v", qMeta)
	}

	badReq := httptest.NewRequest(http.MethodGet, "/api/bots", nil)
	badReq.Header.Set(HeaderProtocol, "not-a-number")
	if bMeta := ParseClientMeta(badReq); bMeta.ProtocolVersion != 1 || bMeta.Declared {
		t.Fatalf("expected invalid header fallback to 1 (declared=false), got %+v", bMeta)
	}
}

func TestCheckClientAndNodeProtocol(t *testing.T) {
	t.Parallel()

	// Omitted proto metadata remains backwards-compatible.
	omitted := ParseClientMeta(httptest.NewRequest(http.MethodGet, "/api/bots", nil))
	if err := CheckClientProtocol(omitted); err != nil {
		t.Fatalf("omitted client proto should be allowed, got %v", err)
	}
	if err := CheckNodeProtocol(omitted, 0); err != nil {
		t.Fatalf("omitted node proto should be allowed, got %v", err)
	}

	// Explicitly declared proto=1 is rejected with protocol_upgrade_required.
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/events?proto=1", nil),
		func() *http.Request {
			req := httptest.NewRequest(http.MethodGet, "/api/bots", nil)
			req.Header.Set(HeaderProtocol, "1")
			return req
		}(),
		httptest.NewRequest(http.MethodGet, "/api/bots?proto=0", nil),
	} {
		err := CheckClientProtocol(ParseClientMeta(r))
		if err == nil {
			t.Fatalf("expected CheckClientProtocol error for %s", r.URL.String())
		}
		payload := WriteErrorPayload(err)
		if payload["code"] != ErrCodeProtocolUpgradeRequired || payload["minProtocol"] != MinClientProtocol {
			t.Fatalf("unexpected client upgrade payload: %+v", payload)
		}
	}

	// Explicitly declared proto=2 and higher are allowed.
	for _, rawURL := range []string{"/api/events?proto=2", "/api/events?proto=3"} {
		if err := CheckClientProtocol(ParseClientMeta(httptest.NewRequest(http.MethodGet, rawURL, nil))); err != nil {
			t.Fatalf("expected %s to be allowed, got %v", rawURL, err)
		}
	}

	// Node enforcement checks both request metadata and explicit body protocolVersion.
	if err := CheckNodeProtocol(ParseClientMeta(httptest.NewRequest(http.MethodGet, "/api/nodes/ws?proto=1", nil)), 0); err == nil {
		t.Fatal("expected CheckNodeProtocol rejection for ?proto=1")
	}
	if err := CheckNodeProtocol(omitted, 1); err == nil {
		t.Fatal("expected CheckNodeProtocol rejection for explicit body protocolVersion=1")
	} else {
		payload := WriteErrorPayload(err)
		if payload["code"] != ErrCodeProtocolUpgradeRequired || payload["minProtocol"] != MinNodeProtocol {
			t.Fatalf("unexpected node upgrade payload: %+v", payload)
		}
	}
	if err := CheckNodeProtocol(ParseClientMeta(httptest.NewRequest(http.MethodGet, "/api/nodes/ws?proto=2", nil)), 2); err != nil {
		t.Fatalf("expected node proto=2 to be allowed, got %v", err)
	}
}

func TestCapabilityNormalizationAndBuilders(t *testing.T) {
	t.Parallel()
	norm := NormalizeCapabilities([]string{" b ", "", "a", "b", "c"})
	if !slices.Equal(norm, []string{"a", "b", "c"}) {
		t.Fatalf("unexpected NormalizeCapabilities: %v", norm)
	}
	if !HasCapability(norm, "b") || HasCapability(norm, "d") || HasCapability(norm, "") {
		t.Fatalf("unexpected HasCapability results for %v", norm)
	}

	noVirt := ServerCapabilities(false)
	if HasCapability(noVirt, CapDesktopVirtualSlots) {
		t.Fatalf("did not expect virtual slots capability when disabled: %v", noVirt)
	}
	if !HasCapability(noVirt, CapBotDesktopBinding) || !HasCapability(noVirt, CapDesktopWSH264) {
		t.Fatalf("expected core server capabilities in %v", noVirt)
	}
	if HasCapability(noVirt, CapDesktopWSHEVC) != HostSupportsDesktopWSHEVC() {
		t.Fatalf("CapDesktopWSHEVC presence=%v, want HostSupportsDesktopWSHEVC()=%v",
			HasCapability(noVirt, CapDesktopWSHEVC), HostSupportsDesktopWSHEVC())
	}

	noHEVC := ServerCapabilitiesWithOptions(ServerCapabilitiesOptions{VirtualSupported: false, HEVCSupported: false})
	if HasCapability(noHEVC, CapDesktopWSHEVC) {
		t.Fatalf("did not expect %s when HEVCSupported=false: %v", CapDesktopWSHEVC, noHEVC)
	}
	if !HasCapability(noHEVC, CapDesktopWSH264) {
		t.Fatalf("expected %s to remain advertised when HEVCSupported=false", CapDesktopWSH264)
	}

	withHEVC := ServerCapabilitiesWithOptions(ServerCapabilitiesOptions{VirtualSupported: false, HEVCSupported: true})
	if !HasCapability(withHEVC, CapDesktopWSHEVC) {
		t.Fatalf("expected %s when HEVCSupported=true: %v", CapDesktopWSHEVC, withHEVC)
	}

	infoNoHEVC := BuildServerInfoWithOptions(ServerCapabilitiesOptions{VirtualSupported: true, HEVCSupported: false})
	if infoNoHEVC.MinClientProtocol != MinClientProtocol || infoNoHEVC.MinNodeProtocol != MinNodeProtocol {
		t.Fatalf("unexpected server info min protocols: %+v", infoNoHEVC)
	}
	if HasCapability(infoNoHEVC.Capabilities, CapDesktopWSHEVC) || !HasCapability(infoNoHEVC.Capabilities, CapDesktopVirtualSlots) {
		t.Fatalf("unexpected BuildServerInfoWithOptions capabilities: %v", infoNoHEVC.Capabilities)
	}

	withVirt := ServerCapabilities(true)
	if !HasCapability(withVirt, CapDesktopVirtualSlots) {
		t.Fatalf("expected virtual slots capability when enabled: %v", withVirt)
	}

	daemonCaps := DaemonCapabilities()
	for _, want := range []string{CapDaemonFailover, CapDaemonLocalNode, CapDaemonTailscale} {
		if !HasCapability(daemonCaps, want) {
			t.Fatalf("missing daemon capability %q in %v", want, daemonCaps)
		}
	}
}

func TestWriteErrorPayload(t *testing.T) {
	t.Parallel()
	wrapped := fmt.Errorf("outer: %w", &UpgradeError{
		Code:               ErrCodeNodeUpgradeRequired,
		Message:            "upgrade node",
		RequiredCapability: CapNodeVirtualSlots,
		MinProtocol:        CurrentProtocol,
	})
	payload := WriteErrorPayload(wrapped)
	if payload["error"] != "upgrade node" || payload["code"] != ErrCodeNodeUpgradeRequired ||
		payload["requiredCapability"] != CapNodeVirtualSlots || payload["minProtocol"] != CurrentProtocol {
		t.Fatalf("unexpected error payload: %+v", payload)
	}
}
