package gateway

import (
	"cmp"

	"github.com/abmbodj/allowance/internal/budget"
	"github.com/abmbodj/allowance/internal/openai"
	"github.com/abmbodj/allowance/internal/provider"
)

// planned is one eligible target with its prepared call.
type planned struct {
	target budget.Target
	// index is the target's position in the route; above 0 is a fallback.
	index int
	call  provider.Call
}

type plan []planned

// plan prepares chat on every target of its route, keeping the eligible in order. It fails
// only when none is, with the first target's reason. An unknown name plans no targets,
// which Admit refuses.
func (g *Gateway) plan(chat *openai.Chat) (plan, error) {
	var p plan
	var first error
	for i, t := range g.policy.Route(chat.Model) {
		call, err := g.adapters[t.Provider].Prepare(chat, t.Model)
		if err != nil {
			first = cmp.Or(first, err)
			continue
		}
		p = append(p, planned{t, i, call})
	}
	if len(p) == 0 && first != nil {
		return nil, first
	}
	return p, nil
}

// demand reserves for every planned target, so falling back can never cost more than the
// hold.
func (p plan) demand(chat *openai.Chat, pol *budget.Policy) budget.Demand {
	var targets []budget.TargetDemand
	for _, pl := range p {
		targets = append(targets, budget.TargetDemand{Model: pl.target.Model, InputTokens: chat.InputTokens(pol.InputBounds(pl.target.Model))})
	}
	return chat.Demand(targets)
}
