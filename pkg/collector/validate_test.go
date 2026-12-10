package collector

import (
	"strings"
	"testing"
)

func TestValidateEndpoint_Valid(t *testing.T) {
	valid := []string{
		"http://vllm-svc:8000/metrics",
		"http://localhost:8000/metrics",
		"https://inference.prod.svc:8000/metrics",
		"http://10.0.0.5:8000/metrics",
		"http://vllm:8000/",
		"http://vllm:8000",
	}
	for _, ep := range valid {
		if err := ValidateEndpoint(ep); err != nil {
			t.Errorf("expected valid endpoint %q, got: %v", ep, err)
		}
	}
}

func TestValidateEndpoint_Invalid(t *testing.T) {
	invalid := []struct {
		endpoint string
		reason   string
	}{
		{"", "empty"},
		{"ftp://host:21/metrics", "wrong scheme"},
		{"http://", "no host"},
		{"http://host:8000/../../../etc/passwd", "path traversal"},
		{"http://host:8000/admin/secret", "wrong path"},
		{"not-a-url", "not a URL"},
	}
	for _, tt := range invalid {
		if err := ValidateEndpoint(tt.endpoint); err == nil {
			t.Errorf("expected error for %s endpoint: %q", tt.reason, tt.endpoint)
		}
	}
}

func TestValidateGPUHourlyRate_Valid(t *testing.T) {
	valid := []float64{0, 0.80, 3.60, 40.0, 100.0}
	for _, rate := range valid {
		if err := ValidateGPUHourlyRate(rate); err != nil {
			t.Errorf("expected valid rate %f, got: %v", rate, err)
		}
	}
}

func TestValidateGPUHourlyRate_Invalid(t *testing.T) {
	if err := ValidateGPUHourlyRate(-1.0); err == nil {
		t.Error("expected error for negative rate")
	}
	if err := ValidateGPUHourlyRate(500.0); err == nil {
		t.Error("expected error for unreasonably high rate")
	}
}

// TestValidateEndpoint_LoopbackAndPrivateAreAllowedOnBothSchemes pins the
// decision the deleted empty branch left ambiguous. That branch sat under
// a comment claiming "Block private/loopback unless explicitly http (dev
// mode)" and had no body, so the stated policy was absent for both
// schemes. Loopback and cluster-private addresses are ACCEPTED on purpose:
// the endpoint is the operator's own -vllm-endpoint flag and the canonical
// deployment scrapes a sidecar on localhost.
//
// The https rows are the ones the old comment gestured at — a reader
// could reasonably have believed https://localhost was rejected, or
// specially allowed. It is neither: scheme plays no part in the host
// decision. If a block is ever added, these rows fail and name exactly
// which hosts stopped working.
func TestValidateEndpoint_LoopbackAndPrivateAreAllowedOnBothSchemes(t *testing.T) {
	allowed := []string{
		"http://localhost:8000/metrics",
		"https://localhost:8000/metrics",
		"http://127.0.0.1:8000/metrics",
		"https://127.0.0.1:8000/metrics",
		"http://0.0.0.0:8000/metrics",
		"https://0.0.0.0:8000/metrics",
		"http://10.0.0.5:8000/metrics",
		"http://192.168.1.5:8000/metrics",
		"http://172.16.0.9:8000/metrics",
	}
	for _, ep := range allowed {
		if err := ValidateEndpoint(ep); err != nil {
			t.Errorf("%q must be accepted (operator-supplied flag, localhost sidecar is the normal case), got: %v", ep, err)
		}
	}
}

// The checks that DO exist, asserted one failure mode at a time with the
// error text, so a future refactor that collapses them into one generic
// "invalid endpoint" message is caught. The pre-existing
// TestValidateEndpoint_Invalid only asserts err != nil, which cannot tell
// a scheme rejection from a path rejection — and after the empty-branch
// deletion it also could not tell "the host check fired" from "nothing
// fired and the path check caught it".
func TestValidateEndpoint_RejectionsNameTheirReason(t *testing.T) {
	cases := []struct {
		endpoint string
		want     string
	}{
		{"", "empty"},
		{"ftp://host:21/metrics", "scheme"},
		{"http://", "host"},
		{"http://host:8000/../../etc/passwd", "traversal"},
		{"http://host:8000/admin/secret", "path"},
	}
	for _, c := range cases {
		err := ValidateEndpoint(c.endpoint)
		if err == nil {
			t.Errorf("%q was accepted; expected rejection mentioning %q", c.endpoint, c.want)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q rejected with %q; message should name the reason (%q) so an operator can fix the flag", c.endpoint, err, c.want)
		}
	}
}
