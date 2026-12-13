package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestGeminiCarbonPricingAliases(t *testing.T) {
	base := &LiteLLMModelPricing{InputCostPerToken: 4e-6, OutputCostPerToken: 20e-6, CacheReadInputTokenCost: 0.2e-6}
	svc := &PricingService{pricingData: map[string]*LiteLLMModelPricing{"gemini-4-carbon": base}}
	for _, model := range []string{
		"gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-carbon-medium", "gemini-4-carbon-low", "gemini-4-carbon-tiered",
		"models/gemini-4-carbon", "projects/p/locations/global/publishers/google/models/gemini-4-carbon-high",
	} {
		t.Run(model, func(t *testing.T) {
			require.Same(t, base, svc.GetIdentifiedModelPricing(model))
		})
	}
	// A separately published tier price must take precedence over base normalization.
	tier := &LiteLLMModelPricing{InputCostPerToken: 3e-6}
	svc.pricingData["gemini-4-carbon-high"] = tier
	require.Same(t, tier, svc.GetIdentifiedModelPricing("gemini-4-carbon-high"))
	require.Equal(t, "gemini-4-carbon-cyber", normalizeGeminiThinkingTierAlias("gemini-4-carbon-cyber"))
}

func TestGeminiCarbonFallbackBilling(t *testing.T) {
	svc := NewBillingService(&config.Config{}, nil)
	tokens := UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}
	pricingAt := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
	for _, model := range []string{"gemini-4-carbon", "gemini-4-carbon-low", "gemini-4-carbon-medium", "gemini-4-carbon-high", "models/gemini-4-carbon", "projects/p/locations/global/publishers/google/models/gemini-4-carbon"} {
		t.Run(model, func(t *testing.T) {
			input := CostInput{Model: model, Tokens: tokens, RateMultiplier: 1, PricingAt: pricingAt}
			cost, err := svc.CalculateCostUnified(input)
			require.NoError(t, err)
			require.InDelta(t, 2, cost.InputCost, 1e-12)
			require.InDelta(t, 10, cost.OutputCost, 1e-12)
			require.InDelta(t, 0.1, cost.CacheReadCost, 1e-12)
			require.InDelta(t, 12.1, cost.TotalCost, 1e-12)
			input.ServiceTier = "priority"
			priority, err := svc.CalculateCostUnified(input)
			require.NoError(t, err)
			require.InDelta(t, 12.1*1.8, priority.TotalCost, 1e-12)
			require.Zero(t, svc.CacheStoragePricePerTokenHour(model))
		})
	}
}

func TestGeminiCarbonBillingAfterIntroductoryPeriod(t *testing.T) {
	cutoff := time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC)
	billing := NewBillingService(&config.Config{}, nil)
	input := CostInput{
		Ctx: context.Background(), Model: "gemini-4-carbon-high", RateMultiplier: 1,
		Tokens: UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000},
	}
	for _, resolver := range []*ModelPricingResolver{nil, NewModelPricingResolver(nil, billing)} {
		input.Resolver = resolver
		input.PricingAt = cutoff.Add(-time.Second)
		cost, err := billing.CalculateCostUnified(input)
		require.NoError(t, err)
		require.InDelta(t, 12.1, cost.TotalCost, 1e-12)

		input.PricingAt = cutoff
		cost, err = billing.CalculateCostUnified(input)
		require.NoError(t, err)
		require.InDelta(t, 24.2, cost.TotalCost, 1e-12)
	}
	input.Group = &Group{ModelPricing: []ChannelModelPricing{
		{Models: []string{input.Model}, InputPrice: float64Ptr(2e-6)},
	}}
	cost, err := billing.CalculateCostUnified(input)
	require.NoError(t, err)
	require.InDelta(t, 2, cost.InputCost, 1e-12, "explicit group rate")
	require.InDelta(t, 20, cost.OutputCost, 1e-12, "unconfigured rate follows the catalog")

	input.Resolved = input.Resolver.Resolve(input.Ctx, PricingInput{Model: input.Model, Group: input.Group, PricingAt: cutoff})
	input.PricingAt = cutoff.Add(-time.Second)
	cost, err = billing.CalculateCostUnified(input)
	require.NoError(t, err)
	require.InDelta(t, 2, cost.InputCost, 1e-12, "keep the pre-resolved group rate")
	require.InDelta(t, 10, cost.OutputCost, 1e-12, "bill at the request time")
}

func TestGeminiCarbonPromoEndsForStalePriorityAfterCatalogUpdate(t *testing.T) {
	catalog := &PricingService{pricingData: map[string]*LiteLLMModelPricing{
		"gemini-4-carbon": {
			InputCostPerToken: 4e-6, InputCostPerTokenPriority: 3.6e-6,
			OutputCostPerToken: 20e-6, OutputCostPerTokenPriority: 18e-6,
			CacheReadInputTokenCost: 0.2e-6, CacheReadInputTokenCostPriority: 0.18e-6,
		},
	}}
	billing := NewBillingService(&config.Config{}, catalog)
	cost, err := billing.CalculateCostUnified(CostInput{
		Model: "gemini-4-carbon", ServiceTier: "priority", RateMultiplier: 1,
		PricingAt: time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC),
		Tokens:    UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000},
	})
	require.NoError(t, err)
	require.InDelta(t, 7.2, cost.InputCost, 1e-12)
	require.InDelta(t, 36, cost.OutputCost, 1e-12)
	require.InDelta(t, 0.36, cost.CacheReadCost, 1e-12)
}

func TestGeminiCarbonHonorsExplicitPriorityOverrideAfterPromo(t *testing.T) {
	catalog := newHotReloadPricingService(t, `{"gemini-4-carbon":{
		"litellm_provider":"gemini","mode":"chat",
		"input_cost_per_token":2e-6,"output_cost_per_token":10e-6,"cache_read_input_token_cost":0.1e-6,
		"input_cost_per_token_priority":3.6e-6,"output_cost_per_token_priority":18e-6,"cache_read_input_token_cost_priority":0.18e-6
	}}`, `{"gemini-4-carbon":{
		"output_cost_per_token":20e-6,"cache_read_input_token_cost":0.25e-6,
		"input_cost_per_token_priority":3.6e-6,"cache_read_input_token_cost_priority":0.18e-6
	}}`)
	billing := NewBillingService(&config.Config{}, catalog)
	input := CostInput{
		Model: "gemini-4-carbon", ServiceTier: "priority", RateMultiplier: 1,
		PricingAt: time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC),
		Tokens:    UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000},
	}
	cost, err := billing.CalculateCostUnified(input)
	require.NoError(t, err)
	require.InDelta(t, 3.6, cost.InputCost, 1e-12)
	require.InDelta(t, 36, cost.OutputCost, 1e-12)
	require.InDelta(t, 0.18, cost.CacheReadCost, 1e-12)
	input.ServiceTier = ""
	cost, err = billing.CalculateCostUnified(input)
	require.NoError(t, err)
	require.InDelta(t, 24.25, cost.TotalCost, 1e-12)
}

func TestGeminiCarbonHonorsCaseInsensitiveOverrideAfterPromotion(t *testing.T) {
	const override = `{"gemini-4-carbon":{"litellm_provider":"gemini","mode":"chat","INPUT_COST_PER_TOKEN":2e-6,"output_cost_per_token":10e-6}}`
	for _, fallback := range []string{
		"",
		`{"gemini-4-carbon":{"litellm_provider":"gemini","mode":"chat","input_cost_per_token":8e-6,"output_cost_per_token":10e-6}}`,
	} {
		prices := newHotReloadPricingService(t, fallback, override)
		billing := NewBillingService(&config.Config{}, prices)
		cost, err := billing.CalculateCostUnified(CostInput{
			Model: "gemini-4-carbon", RateMultiplier: 1,
			PricingAt: time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC),
			Tokens:    UsageTokens{InputTokens: 1_000_000},
		})
		require.NoError(t, err)
		require.InDelta(t, 2, cost.InputCost, 1e-12)
	}
}

func TestGeminiCarbonBillsExplicitZeroPriorityComponents(t *testing.T) {
	const catalog = `{"gemini-4-carbon":{
		"litellm_provider":"gemini","mode":"chat",
		"input_cost_per_token":2e-6,"output_cost_per_token":10e-6,"cache_read_input_token_cost":0.1e-6,
		"input_cost_per_token_priority":3.6e-6,"output_cost_per_token_priority":18e-6,"cache_read_input_token_cost_priority":0.18e-6
	}}`
	for _, tc := range []struct {
		name   string
		patch  string
		output float64
		cache  float64
	}{
		{"one free component", `{"input_cost_per_token_priority":0}`, 36, 0.36},
		{"all free components", `{"input_cost_per_token_priority":0,"output_cost_per_token_priority":0,"cache_read_input_token_cost_priority":0}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prices := newHotReloadPricingService(t, catalog, `{"gemini-4-carbon":`+tc.patch+`}`)
			billing := NewBillingService(&config.Config{}, prices)
			input := CostInput{
				Model: "gemini-4-carbon", RateMultiplier: 1,
				PricingAt: time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC),
				Tokens:    UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000},
			}
			for _, tier := range []string{"priority", "fast"} {
				input.ServiceTier = tier
				cost, err := billing.CalculateCostUnified(input)
				require.NoError(t, err)
				require.Zero(t, cost.InputCost)
				require.InDelta(t, tc.output, cost.OutputCost, 1e-12)
				require.InDelta(t, tc.cache, cost.CacheReadCost, 1e-12)
			}
			input.ServiceTier = ""
			cost, err := billing.CalculateCostUnified(input)
			require.NoError(t, err)
			require.InDelta(t, 24.2, cost.TotalCost, 1e-12)
		})
	}
}

func TestGeminiCarbonZeroPriorityOverridePreservesFallbackForOtherComponents(t *testing.T) {
	prices := newHotReloadPricingService(t, `{"gemini-4-carbon":{
		"litellm_provider":"gemini","mode":"chat",
		"input_cost_per_token":2e-6,"output_cost_per_token":10e-6,"cache_read_input_token_cost":0.1e-6
	}}`, `{"gemini-4-carbon":{"input_cost_per_token_priority":0}}`)
	billing := NewBillingService(&config.Config{}, prices)
	for _, tier := range []string{"priority", "fast"} {
		cost, err := billing.CalculateCostUnified(CostInput{
			Model: "gemini-4-carbon", ServiceTier: tier, RateMultiplier: 1,
			PricingAt: time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC),
			Tokens:    UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000},
		})
		require.NoError(t, err)
		require.Zero(t, cost.InputCost)
		require.InDelta(t, 20, cost.OutputCost, 1e-12)
		require.InDelta(t, 0.2, cost.CacheReadCost, 1e-12)
	}
}

func TestDefaultPricingIncludesGeminiCarbon(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "resources", "model-pricing", "model_prices_and_context_window.json"))
	require.NoError(t, err)
	svc := &PricingService{}
	svc.pricingData, err = svc.parsePricingData(data)
	require.NoError(t, err)
	pricing := svc.GetIdentifiedModelPricing("gemini-4-carbon")
	require.NotNil(t, pricing)
	require.Equal(t, "gemini", pricing.LiteLLMProvider)
	require.InDelta(t, 4e-6, pricing.InputCostPerToken, 1e-15)
	require.InDelta(t, 20e-6, pricing.OutputCostPerToken, 1e-15)
	require.InDelta(t, 0.2e-6, pricing.CacheReadInputTokenCost, 1e-15)
	require.InDelta(t, 7.2e-6, pricing.InputCostPerTokenPriority, 1e-15)
	require.InDelta(t, 36e-6, pricing.OutputCostPerTokenPriority, 1e-15)
	require.InDelta(t, 0.36e-6, pricing.CacheReadInputTokenCostPriority, 1e-15)
	require.Zero(t, pricing.LongContextInputTokenThreshold)
	require.Zero(t, pricing.CacheStorageCostPerTokenPerHour)
	require.Contains(t, svc.ListModelNamesForPlatform(domain.PlatformSpec{LiteLLMProvider: "gemini"}), "gemini-4-carbon")

	var catalog map[string]map[string]any
	require.NoError(t, json.Unmarshal(data, &catalog))
	// The synchronous gateway must not advertise long-decode's separate 1M output limit.
	require.Equal(t, float64(1048576), catalog["gemini-4-carbon"]["max_input_tokens"])
	require.Equal(t, float64(65536), catalog["gemini-4-carbon"]["max_output_tokens"])
	require.Equal(t, float64(65536), catalog["gemini-4-carbon"]["max_tokens"])
}
