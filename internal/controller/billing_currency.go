package controller

import (
	"context"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// Currency is the currency of the prices added from now on ("": cost units)
// after reading the parameters again. known is false until a valid one has
// been read: a price then waits, since the unit it gets stays with it.
func (p *TeamPublisher) Currency(ctx context.Context) (currency string, known bool) {
	if p.params.Name == "" {
		return "", true
	}
	p.readSettings(ctx)
	return p.currencyRead()
}

// currencyRead is the last valid currency read.
func (p *TeamPublisher) currencyRead() (currency string, known bool) {
	if c := p.currency.Load(); c != nil {
		return *c, true
	}
	return "", false
}

// storeCurrency keeps the currency v of the parameters, apart from the other
// settings: prices do not wait for valid team keys. An invalid one keeps the
// last valid one, logged once. first is true for the first valid one: prices
// may wait for it. The caller holds readMu.
func (p *TeamPublisher) storeCurrency(ctx context.Context, v string) (first bool) {
	c, err := billing.ParseCurrency(v)
	if err != nil {
		if p.badCurrency != v {
			p.badCurrency = v
			kept, known := p.currencyRead()
			logf.FromContext(ctx).Error(err, "keeping the last valid currency; new prices wait while there is none",
				"parameter", billing.ParamCurrency, "kept", kept, "known", known)
		}
		return false
	}
	p.badCurrency = ""
	return p.currency.Swap(&c) == nil
}
