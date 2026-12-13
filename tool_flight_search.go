package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func registerFlightSearch(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "flight_search",
		Description: "Search for flights using the Amadeus API. Returns real prices, schedules, and airlines sorted by price. " +
			"Supports one-way and roundtrip. Requires AMADEUS_API_KEY and AMADEUS_API_SECRET env vars (free tier: 2000 req/month at developers.amadeus.com).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input engine.FlightSearchInput) (*mcp.CallToolResult, engine.FlightSearchOutput, error) {
		if input.From == "" || input.To == "" || input.Depart == "" {
			return nil, engine.FlightSearchOutput{}, errors.New("from, to, and depart are required")
		}

		if engine.Cfg.AmadeusAPIKey == "" {
			return nil, engine.FlightSearchOutput{}, errors.New("AMADEUS_API_KEY is not configured")
		}

		cacheKey := engine.CacheKey("flight_search", input.From, input.To, input.Depart, input.Return, input.Class, input.Currency)
		if cached, ok := engine.CacheGet(ctx, cacheKey); ok {
			var out engine.FlightSearchOutput
			if err := json.Unmarshal([]byte(cached.Answer), &out); err == nil {
				return nil, out, nil
			}
		}

		out, err := sources.SearchFlights(ctx, input)
		if err != nil {
			return nil, engine.FlightSearchOutput{}, fmt.Errorf("flight search failed: %w", err)
		}

		if b, err := json.Marshal(out); err == nil {
			engine.CacheSet(ctx, cacheKey, engine.SmartSearchOutput{
				Query:  out.Query,
				Answer: string(b),
			})
		}

		return nil, out, nil
	})
}
