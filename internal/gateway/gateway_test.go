package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serveConns(t *testing.T, conns []Connection) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(listResponse{Connections: conns})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SPRITE_API_BASE", srv.URL)
}

func TestSpritesAPIBasePrefersSpritesUpstream(t *testing.T) {
	conns := []Connection{
		{Provider: "custom_api", ID: "graf", GatewayBase: "gw/graf", BaseAPIURL: "https://grafana.example"},
		{Provider: "custom_api", ID: "spr", GatewayBase: "gw/spr", },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(listResponse{Connections: conns})
	}))
	defer srv.Close()
	conns[1].BaseAPIURL = srv.URL + "/" // the Sprites API itself
	t.Setenv("SPRITE_API_BASE", srv.URL)

	if got := SpritesAPIBase(context.Background(), ""); got != "gw/spr" {
		t.Fatalf("unpinned = %q, want gw/spr", got)
	}
	if got := SpritesAPIBase(context.Background(), "graf"); got != "gw/graf" {
		t.Fatalf("pinned = %q, want gw/graf", got)
	}
}

func TestCustomAPIBaseForJourneys(t *testing.T) {
	serveConns(t, []Connection{
		{Provider: "custom_api", GatewayBase: "gw/graf", BaseAPIURL: "https://grafana.example"},
		{Provider: "custom_api", GatewayBase: "gw/journeys", BaseAPIURL: "https://flyio-journeys-mcp.fly.dev/"},
	})
	if got := CustomAPIBaseFor(context.Background(), "https://flyio-journeys-mcp.fly.dev"); got != "gw/journeys" {
		t.Fatalf("got %q", got)
	}
}
