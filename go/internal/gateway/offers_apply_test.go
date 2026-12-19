package gateway

import (
	"testing"

	"github.com/wxm0394/Switchyard/internal/scheduler"
)

func TestApplyOfferAddsCreatesOnlyAddsIdempotent(t *testing.T) {
	gw := newOffersPlanTestGateway(t)
	key := scheduler.ProviderKey{
		ID: "pkey-mistral", Name: "Mistral Key", ProviderType: "openai",
		EncryptedKey: "enc:x", KeyMask: "m-...1", KeyState: "healthy",
		BaseURL: "https://api.mistral.ai/v1",
	}
	if err := gw.Store.UpsertKey(key); err != nil {
		t.Fatal(err)
	}
	doc := OfferRegistryDocument{
		SchemaVersion: "0.1",
		Offers: []OfferRecord{
			{OfferID: "o1", ProviderID: "mistral", ModelID: "codestral-latest", BaseURL: "https://api.mistral.ai/v1", APIFormat: "openai_compatible", LifecycleState: "active"},
			{OfferID: "o2", ProviderID: "cerebras", ModelID: "gpt-oss-120b", BaseURL: "https://api.cerebras.ai/v1", APIFormat: "openai_compatible", LifecycleState: "active"},
		},
	}
	rep, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created != 1 || len(rep.Results) != 1 || rep.Results[0].ModelID != "mistral/codestral-latest" {
		t.Fatalf("unexpected report %+v", rep)
	}
	routes, _ := gw.Store.ListRoutes()
	if len(routes) != 1 || !routes[0].Enabled || routes[0].ProviderKeyID != "pkey-mistral" {
		t.Fatalf("route not created as expected %+v", routes)
	}
	// Idempotent: second apply creates nothing.
	rep2, err := gw.ApplyOfferAdds(doc, OfferApplyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Created != 0 {
		t.Fatalf("second apply created %d", rep2.Created)
	}
}
