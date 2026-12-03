package main

import "testing"

func TestJourneysAPI(t *testing.T) {
	got := journeysAPI("https://api.sprites.dev/v1/gateway/custom_api/abc/")
	if want := "https://api.sprites.dev/v1/gateway/custom_api/abc/sprites/api/v1"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
