package protocol

import "testing"

func TestGeminiURLForAuthUser(t *testing.T) {
	if got := GeminiURLForAuthUser(0); got != "https://gemini.google.com/app" {
		t.Fatalf("authUser=0: got %q, want clean https://gemini.google.com/app", got)
	}
	if got := GeminiURLForAuthUser(-1); got != "https://gemini.google.com/app" {
		t.Fatalf("authUser=-1: got %q, want clean https://gemini.google.com/app", got)
	}
	if got := GeminiURLForAuthUser(1); got != "https://gemini.google.com/u/1/app" {
		t.Fatalf("authUser=1: got %q, want https://gemini.google.com/u/1/app", got)
	}
}

func TestGeminiConvURL(t *testing.T) {
	if got := GeminiConvURL(0, "abc12345"); got != "https://gemini.google.com/app/abc12345" {
		t.Fatalf("conv authUser=0: got %q", got)
	}
	if got := GeminiConvURL(1, "abc12345"); got != "https://gemini.google.com/u/1/app/abc12345" {
		t.Fatalf("conv authUser=1: got %q", got)
	}
	if got := GeminiConvURL(0, ""); got != "https://gemini.google.com/app" {
		t.Fatalf("conv empty: got %q", got)
	}
}
