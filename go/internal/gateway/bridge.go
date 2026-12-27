package gateway

import (
	"context"

	"github.com/wxm0394/bridge-contracts"
)

// BridgePort is the public boundary between Switchyard runtime behavior and
// the generated WoolRadar bridge contracts. Parsing and validation remain in
// the gateway adapter; callers only exchange generated contract values.
type BridgePort interface {
	FetchOffers(ctx context.Context) (*contracts.OfferRegistryDocument, error)
	EmitLifecycle(ev contracts.LifecycleEvent)
}

var _ BridgePort = (*Gateway)(nil)
