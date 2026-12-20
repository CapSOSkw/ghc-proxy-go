package core

import (
	"context"
	"testing"
)

func TestModelSupportsIgnoresV1Prefix(t *testing.T) {
	m := Model{SupportedEndpoints: []string{"/responses", "/v1/messages"}}
	cases := map[string]bool{
		"/v1/responses":        true,
		"/responses":           true,
		"/v1/messages":         true,
		"/messages":            true,
		"/chat/completions":    false,
		"/v1/chat/completions": false,
	}
	for ep, want := range cases {
		if got := m.Supports(ep); got != want {
			t.Errorf("Supports(%q) = %v, want %v", ep, got, want)
		}
	}
	if (Model{}).Supports("/responses") {
		t.Error("empty endpoint list must support nothing")
	}
}

func TestMetaFromWithoutValueIsNoop(t *testing.T) {
	m := MetaFrom(context.Background())
	m.SetModel("a", "b")
	m.SetUsage(1, 2, 3)
}
