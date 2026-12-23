package gateway

import (
	"errors"
	"math"
	"regexp"
	"strings"
)

// Rate is the notional price of a model in USD per million tokens.
type Rate struct {
	InputPerMTok  float64
	OutputPerMTok float64
}

func (r Rate) validate() error {
	for _, v := range []float64{r.InputPerMTok, r.OutputPerMTok} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("rates must be finite, non-negative numbers")
		}
	}
	return nil
}

func (r Rate) cost(promptTokens, completionTokens int64) float64 {
	return (float64(promptTokens)*r.InputPerMTok + float64(completionTokens)*r.OutputPerMTok) / 1e6
}

// DefaultFallbackRate prices models missing from the rate table. It is above
// every built-in rate on purpose: an unknown model must exhaust a cost cap too
// early rather than run for free.
var DefaultFallbackRate = Rate{InputPerMTok: 15, OutputPerMTok: 75}

// DefaultRates returns the built-in notional list prices. Subscription and
// self-hosted deployments should override them through Config.Rates. Where a
// price depends on prompt size the higher tier is listed.
func DefaultRates() map[string]Rate {
	return map[string]Rate{
		"claude-fable-5-2":  {InputPerMTok: 8, OutputPerMTok: 40},
		"claude-fable-5-1":  {InputPerMTok: 10, OutputPerMTok: 50},
		"claude-fable-5":    {InputPerMTok: 10, OutputPerMTok: 50},
		"claude-opus-5-6":   {InputPerMTok: 4, OutputPerMTok: 20},
		"claude-opus-5-5":   {InputPerMTok: 4, OutputPerMTok: 20},
		"claude-opus-5":     {InputPerMTok: 5, OutputPerMTok: 25},
		"claude-opus-4-8":   {InputPerMTok: 5, OutputPerMTok: 25},
		"claude-opus-4-7":   {InputPerMTok: 5, OutputPerMTok: 25},
		"claude-opus-4-6":   {InputPerMTok: 5, OutputPerMTok: 25},
		"claude-sonnet-5-6": {InputPerMTok: 2, OutputPerMTok: 10},
		"claude-sonnet-5-5": {InputPerMTok: 2, OutputPerMTok: 10},
		"claude-sonnet-5":   {InputPerMTok: 2, OutputPerMTok: 10},
		"claude-sonnet-4-6": {InputPerMTok: 3, OutputPerMTok: 15},
		"claude-haiku-5-5":  {InputPerMTok: 0.5, OutputPerMTok: 2.5},
		"claude-haiku-4-5":  {InputPerMTok: 1, OutputPerMTok: 5},
	}
}

var modelSnapshotSuffix = regexp.MustCompile(`[-@]\d{4}-?\d{2}-?\d{2}$`)

// normalizeModel maps provider-qualified and dated names to a rate table key:
// "anthropic/claude-opus-5.6" and "claude-opus-5-6-20260101" both become
// "claude-opus-5-6". Other suffixes are kept, so a "-pro" variant never
// inherits the price of its cheaper base model.
func normalizeModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(model, "/"); i >= 0 {
		model = model[i+1:]
	}
	model = modelSnapshotSuffix.ReplaceAllString(model, "")
	return strings.ReplaceAll(model, ".", "-")
}
