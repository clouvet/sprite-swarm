package main

import (
	"context"
	"log"
	"os"
	"strings"

	"github.com/clouvet/sprite-swarm/internal/gateway"
)

// journeysUpstream is what the org's Journeys custom_api connector fronts.
const journeysUpstream = "https://flyio-journeys-mcp.fly.dev"

// setupJourneys sets JOURNEYS_API to the Journeys connector's gateway URL so
// agents can curl it by sprite identity, with no key on the sprite.
func setupJourneys(ctx context.Context) {
	if os.Getenv("JOURNEYS_API") != "" {
		return
	}
	if base := gateway.CustomAPIBaseFor(ctx, journeysUpstream); base != "" {
		os.Setenv("JOURNEYS_API", journeysAPI(base))
		log.Printf("journeys: JOURNEYS_API set from connector")
	}
}

func journeysAPI(gatewayBase string) string {
	return strings.TrimRight(gatewayBase, "/") + "/sprites/api/v1"
}
