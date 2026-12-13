package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	// amadeusTokenURL is the Amadeus OAuth2 token endpoint (not credentials).
	amadeusTokenURL            = "https://test.api.amadeus.com/v1/security/oauth2/token" //nolint:gosec // URL endpoint, not a secret
	amadeusFlightsURL          = "https://test.api.amadeus.com/v2/shopping/flight-offers"
	amadeusTokenTTL            = 25 * time.Minute // tokens live 30m, refresh 5m early
	amadeusMaxOffers           = 20
	googleFlightsURLMinDateLen = 10
)

// amadeusToken caches the OAuth2 bearer token.
var (
	amadeusTokenMu      sync.Mutex
	amadeusAccessToken  string
	amadeusTokenExpires time.Time
)

// amadeusGetToken fetches or returns a cached Amadeus OAuth2 token.
func amadeusGetToken(ctx context.Context) (string, error) {
	amadeusTokenMu.Lock()
	defer amadeusTokenMu.Unlock()

	if amadeusAccessToken != "" && time.Now().Before(amadeusTokenExpires) {
		return amadeusAccessToken, nil
	}

	apiKey := engine.Cfg.AmadeusAPIKey
	apiSecret := engine.Cfg.AmadeusAPISecret
	if apiKey == "" || apiSecret == "" {
		return "", errors.New("AMADEUS_API_KEY and AMADEUS_API_SECRET are required")
	}

	body := url.Values{}
	body.Set("grant_type", "client_credentials")
	body.Set("client_id", apiKey)
	body.Set("client_secret", apiSecret)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, amadeusTokenURL, strings.NewReader(body.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := fetch.RetryHTTP(ctx, fetch.DefaultRetryConfig, func() (*http.Response, error) {
		return engine.HTTPClient().Do(req)
	})
	if err != nil {
		return "", fmt.Errorf("amadeus token request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("amadeus token endpoint returned status %d", resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", fmt.Errorf("amadeus token decode failed: %w", err)
	}

	amadeusAccessToken = tokenResp.AccessToken
	amadeusTokenExpires = time.Now().Add(amadeusTokenTTL)
	return amadeusAccessToken, nil
}

// amadeusFlightOffersResponse is the raw Amadeus API response.
type amadeusFlightOffersResponse struct {
	Data []amadeusOffer `json:"data"`
}

type amadeusOffer struct {
	ID                     string                `json:"id"`
	Itineraries            []amadeusItinerary    `json:"itineraries"`
	Price                  amadeusPrice          `json:"price"`
	PricingOptions         amadeusPricingOptions `json:"pricingOptions"`
	ValidatingAirlineCodes []string              `json:"validatingAirlineCodes"`
}

type amadeusItinerary struct {
	Duration string           `json:"duration"` // ISO 8601 e.g. PT8H19M
	Segments []amadeusSegment `json:"segments"`
}

type amadeusSegment struct {
	Departure     amadeusEndpoint `json:"departure"`
	Arrival       amadeusEndpoint `json:"arrival"`
	CarrierCode   string          `json:"carrierCode"`
	Number        string          `json:"number"`
	NumberOfStops int             `json:"numberOfStops"`
}

type amadeusEndpoint struct {
	IATACode string `json:"iataCode"`
	Terminal string `json:"terminal,omitempty"`
	At       string `json:"at"` // "2026-02-24T20:44:00"
}

type amadeusPrice struct {
	Currency   string `json:"currency"`
	Total      string `json:"total"`
	GrandTotal string `json:"grandTotal"`
}

type amadeusPricingOptions struct {
	IncludedCheckedBagsOnly bool `json:"includedCheckedBagsOnly"`
}

// parseDuration converts ISO 8601 duration (PT8H19M) to human-readable (8h 19m).
func parseDuration(iso string) string {
	iso = strings.TrimPrefix(iso, "PT")
	iso = strings.ToLower(iso)
	iso = strings.ReplaceAll(iso, "h", "h ")
	// lowercase already converts "M" → "m"; no further replacement needed
	return strings.TrimSpace(iso)
}

// SearchFlights queries the Amadeus Flight Offers Search API.
func SearchFlights(ctx context.Context, input engine.FlightSearchInput) (engine.FlightSearchOutput, error) {
	token, err := amadeusGetToken(ctx)
	if err != nil {
		return engine.FlightSearchOutput{}, err
	}

	// Build query params
	params := url.Values{}
	params.Set("originLocationCode", strings.ToUpper(input.From))
	params.Set("destinationLocationCode", strings.ToUpper(input.To))
	params.Set("departureDate", input.Depart)
	adults := input.Adults
	if adults <= 0 {
		adults = 1
	}
	params.Set("adults", strconv.Itoa(adults))
	params.Set("nonStop", "false")
	params.Set("max", strconv.Itoa(amadeusMaxOffers))
	params.Set("currencyCode", currencyOrDefault(input.Currency))

	if input.Return != "" {
		params.Set("returnDate", input.Return)
	}
	if input.Class != "" {
		params.Set("travelClass", amadeusClass(input.Class))
	}

	reqURL := amadeusFlightsURL + "?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return engine.FlightSearchOutput{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := fetch.RetryHTTP(ctx, fetch.DefaultRetryConfig, func() (*http.Response, error) {
		return engine.HTTPClient().Do(req)
	})
	if err != nil {
		return engine.FlightSearchOutput{}, fmt.Errorf("amadeus flights request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return engine.FlightSearchOutput{}, fmt.Errorf("amadeus flights API returned status %d", resp.StatusCode)
	}

	var raw amadeusFlightOffersResponse
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return engine.FlightSearchOutput{}, fmt.Errorf("amadeus response decode failed: %w", err)
	}

	offers := convertOffers(raw.Data, input.Return != "")

	// Sort by price ascending
	sort.Slice(offers, func(i, j int) bool {
		return offers[i].PriceTotal < offers[j].PriceTotal
	})

	return engine.FlightSearchOutput{
		Query:  fmt.Sprintf("%s → %s, %s", strings.ToUpper(input.From), strings.ToUpper(input.To), input.Depart),
		Offers: offers,
		Source: "amadeus",
	}, nil
}

// convertOffers maps raw Amadeus offers to FlightOffer structs.
func convertOffers(raw []amadeusOffer, isRoundtrip bool) []engine.FlightOffer {
	var offers []engine.FlightOffer
	for _, o := range raw {
		if len(o.Itineraries) == 0 {
			continue
		}

		out := engine.FlightOffer{
			Currency:   o.Price.Currency,
			PriceTotal: o.Price.GrandTotal,
			Airlines:   o.ValidatingAirlineCodes,
		}

		// Outbound itinerary
		out1 := o.Itineraries[0]
		out.Duration = parseDuration(out1.Duration)
		if len(out1.Segments) > 0 {
			first := out1.Segments[0]
			last := out1.Segments[len(out1.Segments)-1]
			out.Departure = first.Departure.At
			out.Arrival = last.Arrival.At
			out.FromAirport = first.Departure.IATACode
			out.ToAirport = last.Arrival.IATACode
			out.Stops = len(out1.Segments) - 1
		}

		// Return itinerary (roundtrip)
		if isRoundtrip && len(o.Itineraries) > 1 {
			ret := o.Itineraries[1]
			out.ReturnDuration = parseDuration(ret.Duration)
			if len(ret.Segments) > 0 {
				first := ret.Segments[0]
				last := ret.Segments[len(ret.Segments)-1]
				out.ReturnDeparture = first.Departure.At
				out.ReturnArrival = last.Arrival.At
				out.ReturnStops = len(ret.Segments) - 1
			}
		}

		// Build Google Flights booking URL
		out.BookingURL = buildGoogleFlightsURL(out)

		offers = append(offers, out)
	}
	return offers
}

// buildGoogleFlightsURL constructs a Google Flights search URL for the offer.
func buildGoogleFlightsURL(o engine.FlightOffer) string {
	dep := ""
	if len(o.Departure) >= googleFlightsURLMinDateLen {
		dep = o.Departure[:googleFlightsURLMinDateLen]
	}
	ret := ""
	if len(o.ReturnDeparture) >= googleFlightsURLMinDateLen {
		ret = o.ReturnDeparture[:googleFlightsURLMinDateLen]
	}
	base := fmt.Sprintf("https://www.google.com/travel/flights/search?q=Flights+from+%s+to+%s", o.FromAirport, o.ToAirport)
	if dep != "" {
		base += "+on+" + dep
	}
	if ret != "" {
		base += "+returning+" + ret
	}
	return base
}

func currencyOrDefault(c string) string {
	if c == "" {
		return "USD"
	}
	return strings.ToUpper(c)
}

func amadeusClass(c string) string {
	switch strings.ToLower(c) {
	case "business":
		return "BUSINESS"
	case "first":
		return "FIRST"
	case "premium", "premium_economy":
		return "PREMIUM_ECONOMY"
	default:
		return "ECONOMY"
	}
}
