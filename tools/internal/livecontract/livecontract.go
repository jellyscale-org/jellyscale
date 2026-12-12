// Package livecontract reads the contract a jellyscale target publishes, so
// tools can work from what the deployment serves rather than a copied list.
// One Read makes one request and returns every part a tool needs: reasons with
// their status and actions, the actions themselves, and each operation's
// refusals. More operation fields can be added to Operation as tools need them.
package livecontract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

var (
	// ErrUnreachable means the target did not answer with the contract.
	ErrUnreachable = errors.New("contract unreachable")
	// ErrMissingRefusals means the contract names no reasons or no operation refusals.
	ErrMissingRefusals = errors.New("contract refusal list missing")
	// ErrMalformed means the contract's refusal parts cannot be read as published.
	ErrMalformed = errors.New("contract malformed")
)

const contractPath = "/api/v1/contract"

// Reason is one published refusal reason and the actions an app may answer
// with: Action alone when there is one, Actions when there is more than one.
type Reason struct {
	Status  int      `json:"status"`
	Action  string   `json:"action"`
	Actions []string `json:"actions"`
}

// Operation is one published operation and the refusals it names.
type Operation struct {
	ID       string   `json:"operationId"`
	Path     string   `json:"-"`
	Method   string   `json:"-"`
	Refusals []string `json:"x-refusals"`
}

// Document is the published contract's refusal parts.
type Document struct {
	Reasons    map[string]Reason
	Actions    map[string]string
	Operations []Operation
}

type rawDocument struct {
	Reasons map[string]Reason                     `json:"x-reasons"`
	Actions map[string]string                     `json:"x-actions"`
	Paths   map[string]map[string]json.RawMessage `json:"paths"`
}

// Read fetches the target's contract once and checks that its refusal parts
// can be read: every reason's action is published, and every operation's
// refusal is a published reason. A failure leaves no partial document to use.
func Read(ctx context.Context, target string) (*Document, error) {
	client := &http.Client{
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(target, "/")+contractPath, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, plainError(err))
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, plainError(err))
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, plainError(err))
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: GET %s answered %d", ErrUnreachable, contractPath, response.StatusCode)
	}

	var raw rawDocument
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if len(raw.Reasons) == 0 {
		return nil, fmt.Errorf("%w: no x-reasons", ErrMissingRefusals)
	}
	for reason, item := range raw.Reasons {
		if _, ok := raw.Actions[item.Action]; !ok {
			return nil, fmt.Errorf("%w: %s names action %s, which x-actions does not publish", ErrMalformed, reason, item.Action)
		}
		for _, action := range item.Actions {
			if _, ok := raw.Actions[action]; !ok {
				return nil, fmt.Errorf("%w: %s names action %s, which x-actions does not publish", ErrMalformed, reason, action)
			}
		}
	}

	var operations []Operation
	refusals := 0
	for path, methods := range raw.Paths {
		for method, data := range methods {
			var operation Operation
			if err := json.Unmarshal(data, &operation); err != nil {
				return nil, fmt.Errorf("%w: %s %s: %v", ErrMalformed, method, path, err)
			}
			operation.Path, operation.Method = path, method
			for _, reason := range operation.Refusals {
				refusals++
				if _, ok := raw.Reasons[reason]; !ok {
					return nil, fmt.Errorf("%w: operation %s refuses with %s, which x-reasons does not publish", ErrMalformed, operation.ID, reason)
				}
			}
			operations = append(operations, operation)
		}
	}
	if refusals == 0 {
		return nil, fmt.Errorf("%w: no operation publishes x-refusals", ErrMissingRefusals)
	}
	sort.Slice(operations, func(first, second int) bool {
		return operations[first].Path+operations[first].Method < operations[second].Path+operations[second].Method
	})
	return &Document{Reasons: raw.Reasons, Actions: raw.Actions, Operations: operations}, nil
}

// plainError drops the address from a request error: a target's address can
// carry a media link's permission, and must never reach a tool's error text.
func plainError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return fmt.Errorf("%s: %s", failed.Op, failed.Err)
	}
	return err
}
