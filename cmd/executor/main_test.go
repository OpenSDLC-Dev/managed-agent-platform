package main

import (
	"strings"
	"testing"
)

// The third allowed-hosts list goes through the front end the two API lists
// share, and alone still converts a Unicode name to its A-label (plan 43, #609).
// The API lists refuse one, as the reference does (#614).
func TestSplitDomainsStoresTheALabel(t *testing.T) {
	got, err := splitDomains("b\u00fccher.example, *.B\u00dcCHER.example ,API.example.com")
	if err != nil {
		t.Fatalf("splitDomains: %v", err)
	}
	want := []string{"xn--bcher-kva.example", "*.xn--bcher-kva.example", "API.example.com"}
	if len(got) != len(want) {
		t.Fatalf("splitDomains = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("splitDomains[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if _, err := splitDomains("\u00e4-.example"); err == nil {
		t.Error("a Unicode name IDNA refuses must still fail startup")
	}
}

// The deployed executor must reject an incomplete gate before opening the
// database, for either backend. An invalid DSN prevents any real connection.
func TestExecutorRequiresGate(t *testing.T) {
	const image, url = "registry.example/gate:1", "http://controlplane:8080"
	t.Setenv("DATABASE_URL", "postgres://%")
	t.Setenv("EXECUTOR_GATE_IMAGE", image)
	t.Setenv("CONTROLPLANE_URL", url)
	if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), "parse dsn") {
		t.Fatalf("complete configuration should reach the database, got %v", err)
	}
	for _, tc := range []struct{ name, image, url, missing string }{
		{"both absent", "", "", "EXECUTOR_GATE_IMAGE"},
		{"image absent", "", url, "EXECUTOR_GATE_IMAGE"},
		{"url absent", image, "", "CONTROLPLANE_URL"},
		{"blank image", " \t", url, "EXECUTOR_GATE_IMAGE"},
		{"blank url", image, " \t", "CONTROLPLANE_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EXECUTOR_GATE_IMAGE", tc.image)
			t.Setenv("CONTROLPLANE_URL", tc.url)
			err := run(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.missing+" is required") {
				t.Fatalf("startup error = %v, want missing %s", err, tc.missing)
			}
		})
	}
}
