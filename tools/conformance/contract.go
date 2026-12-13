// The target's live contract, read at run time through the one shared
// reader (tools/internal/livecontract) — the pilot reads its refusal
// vocabulary from the same package. The version comes from the target's
// identity and is set on the client, so every path the suite calls is
// built at the version the target actually publishes; the contract
// document itself is fetched at that version and parsed by the reader.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"jellyscale/tools/internal/livecontract"
	"jellyscale/tools/internal/probeclient"
)

// fetchContract reads the target's identity for its version, sets that
// version on the client, then reads the contract at it. Those two
// addresses — /api and /api/{version}/contract — are the well-known
// entry every client starts from; everything after them comes from the
// document itself. An unreadable contract is an error the run reports
// by name; flows then proceed against no document, and the report is
// still written.
func fetchContract(ctx context.Context, api *probeclient.Client) (*livecontract.Document, string, error) {
	_, identityPath, _ := probeclient.OperationCall("identity", "")
	got, err := api.Send(ctx, "GET", identityPath, "", nil)
	if err != nil {
		return nil, "", err
	}
	if got.Status != 200 {
		return nil, "", fmt.Errorf("reading identity: status %d", got.Status)
	}
	var identity struct {
		Versions []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(got.Body, &identity); err != nil {
		return nil, "", fmt.Errorf("reading identity: %w", err)
	}
	if len(identity.Versions) == 0 || identity.Versions[0].Version == "" {
		return nil, "", fmt.Errorf("the identity names no contract version")
	}
	version := identity.Versions[0].Version
	api.Version = version
	_, contractPath, _ := probeclient.OperationCall("contract", version)
	got, err = api.Send(ctx, "GET", contractPath, "", nil)
	if err != nil {
		return nil, version, err
	}
	if got.Status != 200 {
		return nil, version, fmt.Errorf("reading the contract: status %d", got.Status)
	}
	doc, err := livecontract.Parse(got.Body)
	if err != nil {
		return nil, version, err
	}
	return doc, version, nil
}

// sortedKeys lists a contract table's names in a stable order, for
// checks and generated docs alike.
func sortedKeys[V any](table map[string]V) []string {
	names := make([]string, 0, len(table))
	for name := range table {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
