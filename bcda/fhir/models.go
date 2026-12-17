// fhir package contains structs representing FHIR data.
// These data models are a lighter weight definition contain certain fields needed for BCDA
package fhir

import "time"

type Resource struct {
	ResourceType string `json:"resourceType"`
	ID           string `json:"id"`
	Meta         struct {
		LastUpdated time.Time `json:"lastUpdated"`
	} `json:"meta"`
	Total uint `json:"total"`
}

type Bundle struct {
	Resource
	Links []struct {
		Relation string `json:"relation"`
		URL      string `json:"url"`
	} `json:"link"`
	Entries []BundleEntry `json:"entry"`
}

// EOB FLOW Step 9
// Modeling each entry as map[string]interface{} forces json.Unmarshal to allocate Go maps,
// slices, and interfaces for every field in every EoB claim,
// even though fhirBundleToResourceNDJSON only re-marshals entry["resource"] straight to NDJSON.
// HOW TO FIX (Option 1): Replace with `type BundleEntry struct { Resource json.RawMessage `json:"resource"` }`
// (also remove the unused duplicate BundleEntry in bcda/client/fhir/client.go and update map-indexing tests).
type BundleEntry map[string]interface{}
