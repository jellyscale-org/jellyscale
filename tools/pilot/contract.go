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
	contract, err := livecontract.Read(ctx, target)
	if err != nil {
		return nil, err
	}
	vocabulary := make(map[string]bool, len(contract.Reasons))
	for reason := range contract.Reasons {
		vocabulary[reason] = true
	}
	return vocabulary, nil
}
