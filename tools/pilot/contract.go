// The pilot's refusal vocabulary is read from the contract the target serves,
// once before a run measures anything. The reader itself lives where other
// tools can use it too; here the published reasons are reduced to the names
// the results may admit.
package main

import (
	"context"

	"jellyscale/tools/internal/livecontract"
)

// readRefusals reads the target's contract once, before the run asks it
// anything else. A name the contract no longer publishes cannot reach a
// result; a failure to read it stops the run with the reader's named error.
func readRefusals(ctx context.Context, target string) (map[string]bool, error) {
	reasons, _, err := readContractVocabulary(ctx, target)
	return reasons, err
}

// readContractVocabulary reads both refusal reasons and refusal actions from
// the target's published contract.
func readContractVocabulary(ctx context.Context, target string) (reasons, actions map[string]bool, err error) {
	contract, err := livecontract.Read(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	reasons = make(map[string]bool, len(contract.Reasons))
	for reason := range contract.Reasons {
		reasons[reason] = true
	}
	actions = make(map[string]bool, len(contract.Actions))
	for action := range contract.Actions {
		actions[action] = true
	}
	return reasons, actions, nil
}
