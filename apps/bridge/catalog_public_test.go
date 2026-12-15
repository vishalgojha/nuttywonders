package main

import (
	"encoding/json"
	"net/http"
	"sort"
	"testing"
)

// costFields are the internal figures that must never reach a shopper's
// browser. They stay on Product for Studio and the admin API.
var costFields = []string{
	"cost_ingredient_inr",
	"cost_packaging_inr",
	"cost_labour_inr",
	"cost_overhead_inr",
	"cost_total_inr",
	"margin_pct",
}

// The public list strips cost and margin even when the upstream row carries
// them, so a future change to the SELECT cannot leak them again.
func TestPublicProductListOmitsCostAndMargin(t *testing.T) {
	fake := newFakePostgREST(t)
	fake.responses["/products"] = []map[string]any{{
		"id":                  7,
		"slug":                "ragi-brownie",
		"name":                "Ragi Brownie",
		"tagline":             "Fudgy",
		"description":         "Ragi and jaggery.",
		"category":            "brownies",
		"pack_size_g":         200,
		"shelf_life_days":     20,
		"ingredients":         []string{"ragi", "jaggery"},
		"allergens":           []string{"none"},
		"price_inr":           349,
		"stock_packs":         10,
		"sort_order":          3,
		"is_active":           true,
		"cost_ingredient_inr": 1111, // arbitrary fixtures, not shop figures
		"cost_packaging_inr":  2222,
		"cost_labour_inr":     3333,
		"cost_overhead_inr":   4444,
	}}
	server, _ := newTestServer(t, fake.client())

	status, payload := doJSON(t, server.Client(), http.MethodGet, server.URL+"/api/products", nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	products, ok := payload["products"].([]any)
	if !ok || len(products) != 1 {
		t.Fatalf("products = %#v, want one row", payload["products"])
	}
	first := products[0].(map[string]any)

	for _, key := range costFields {
		if _, present := first[key]; present {
			t.Errorf("public product still exposes %q", key)
		}
	}

	want := map[string]any{
		"id":              float64(7),
		"slug":            "ragi-brownie",
		"name":            "Ragi Brownie",
		"tagline":         "Fudgy",
		"description":     "Ragi and jaggery.",
		"category":        "brownies",
		"pack_size_g":     float64(200),
		"price_inr":       float64(349),
		"stock_packs":     float64(10),
		"sort_order":      float64(3),
		"shelf_life_days": float64(20),
	}
	for key, value := range want {
		if first[key] != value {
			t.Errorf("public product %s = %#v, want %#v", key, first[key], value)
		}
	}
}

// Studio keeps the fields: the Product struct still serialises them.
func TestProductJSONKeepsCostForStudio(t *testing.T) {
	margin := 42.0
	raw, err := json.Marshal(Product{CostTotalINR: 1111, MarginPct: &margin})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range costFields {
		if _, present := fields[key]; !present {
			t.Errorf("Product no longer serialises %q for Studio", key)
		}
	}
}

// The public shape is exactly Product minus the cost fields, so a new Product
// field forces a decision instead of silently appearing in public responses.
func TestPublicProductShapeIsProductMinusCostFields(t *testing.T) {
	rawProduct, err := json.Marshal(Product{})
	if err != nil {
		t.Fatalf("marshal product: %v", err)
	}
	rawPublic, err := json.Marshal(publicProduct{})
	if err != nil {
		t.Fatalf("marshal public product: %v", err)
	}
	var product, public map[string]any
	_ = json.Unmarshal(rawProduct, &product)
	_ = json.Unmarshal(rawPublic, &public)

	var productKeys, publicKeys []string
	for key := range product {
		productKeys = append(productKeys, key)
	}
	for key := range public {
		publicKeys = append(publicKeys, key)
	}
	sort.Strings(productKeys)
	sort.Strings(publicKeys)

	want := make([]string, 0, len(productKeys))
	for _, key := range productKeys {
		if !containsString(costFields, key) {
			want = append(want, key)
		}
	}
	if len(want) != len(publicKeys) {
		t.Fatalf("public fields = %v, want %v", publicKeys, want)
	}
	for i := range want {
		if want[i] != publicKeys[i] {
			t.Fatalf("public fields = %v, want %v", publicKeys, want)
		}
	}
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
