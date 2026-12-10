package collector

import (
	"fmt"
	"net/url"
	"strings"
)

// ValidateEndpoint ensures a metrics endpoint URL is safe to scrape.
func ValidateEndpoint(endpoint string) error {
	if endpoint == "" {
		return fmt.Errorf("endpoint is empty")
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("endpoint scheme must be http or https, got %q", u.Scheme)
	}

	if u.Host == "" {
		return fmt.Errorf("endpoint must have a host")
	}

	// No private/loopback/link-local policy here, deliberately. A block
	// used to be implied by a comment reading "Block private/loopback
	// unless explicitly http (dev mode)" above an `if u.Scheme ==
	// "https"` whose body was a single comment and no statement — it
	// blocked nothing, for either scheme, and the test table has always
	// listed http://localhost:8000/metrics and http://10.0.0.5:8000/metrics
	// as VALID, so the comment contradicted both the code under it and
	// the tests beside it.
	//
	// Allowing them is correct for this caller: `endpoint` is the
	// -vllm-endpoint CLI flag (main.go:29), supplied by the operator who
	// is already running the process, and the canonical deployment
	// scrapes a vLLM sidecar on localhost or a cluster-private service
	// address. There is no attacker-controlled input to this function,
	// so there is no SSRF to prevent and a loopback block would refuse
	// the primary use case.
	//
	// If an endpoint ever arrives from a request, a config file written
	// by someone other than the operator, or a CRD field, this is where
	// the block goes — and it must be a returned error, not a branch
	// with an empty body.

	// Block path traversal
	if strings.Contains(u.Path, "..") {
		return fmt.Errorf("endpoint path contains traversal")
	}

	// Must end in /metrics or be root
	if u.Path != "" && u.Path != "/" && u.Path != "/metrics" {
		return fmt.Errorf("endpoint path should be /metrics, got %q", u.Path)
	}

	return nil
}

// ValidateGPUHourlyRate ensures the rate is sane.
func ValidateGPUHourlyRate(rate float64) error {
	if rate < 0 {
		return fmt.Errorf("GPU hourly rate cannot be negative: %f", rate)
	}
	if rate > 200 {
		return fmt.Errorf("GPU hourly rate %f seems unreasonably high (max $200/hr)", rate)
	}
	return nil
}
