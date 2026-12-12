// The pilot's refusal vocabulary is read from the contract the target serves,
// once before a run measures anything. A reason the contract no longer
// publishes cannot reach a result.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

var (
	errContractUnreachable       = errors.New("contract unreachable")
	errContractRefusalsMissing   = errors.New("contract refusal list missing")
	errContractRefusalsMalformed = errors.New("contract refusal list malformed")
)

type publishedReason struct {
	Action  string   `json:"action"`
	Actions []string `json:"actions"`
}

// readRefusals reads the target's published contract once, before the run
// asks it anything else. The vocabulary is every reason under x-reasons; an
// operation's x-refusals must name one of them, and a reason's action must be
// published under x-actions, or the contract cannot be read as a refusal list.
func readRefusals(ctx context.Context, api *client) (map[string]bool, error) {
	got, err := api.send(ctx, http.MethodGet, "/api/v1/contract", "", nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errContractUnreachable, err)
	}
	if got.status != http.StatusOK {
		return nil, fmt.Errorf("%w: GET /api/v1/contract answered %d", errContractUnreachable, got.status)
	}
	var contract struct {
		Reasons map[string]publishedReason `json:"x-reasons"`
		Actions map[string]json.RawMessage `json:"x-actions"`
		Paths   map[string]map[string]struct {
			Refusals []string `json:"x-refusals"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(got.body, &contract); err != nil {
		return nil, fmt.Errorf("%w: %v", errContractRefusalsMalformed, err)
	}
	if len(contract.Reasons) == 0 {
		return nil, fmt.Errorf("%w: no x-reasons", errContractRefusalsMissing)
	}
	for reason, item := range contract.Reasons {
		if _, ok := contract.Actions[item.Action]; !ok {
			return nil, fmt.Errorf("%w: %s names action %s, which x-actions does not publish", errContractRefusalsMalformed, reason, item.Action)
		}
		for _, action := range item.Actions {
			if _, ok := contract.Actions[action]; !ok {
				return nil, fmt.Errorf("%w: %s names action %s, which x-actions does not publish", errContractRefusalsMalformed, reason, action)
			}
		}
	}
	vocabulary := make(map[string]bool, len(contract.Reasons))
	for reason := range contract.Reasons {
		vocabulary[reason] = true
	}
	refusals := 0
	for _, methods := range contract.Paths {
		for _, operation := range methods {
			for _, reason := range operation.Refusals {
				refusals++
				if !vocabulary[reason] {
					return nil, fmt.Errorf("%w: an operation refuses with %s, which x-reasons does not publish", errContractRefusalsMalformed, reason)
				}
			}
		}
	}
	if refusals == 0 {
		return nil, fmt.Errorf("%w: no operation publishes x-refusals", errContractRefusalsMissing)
	}
	return vocabulary, nil
}
