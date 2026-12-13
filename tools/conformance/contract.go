// The target's live contract, read at run time through the one shared
// reader (tools/internal/livecontract) — the pilot reads its refusal
// vocabulary from the same package. This file only bridges that reader to
// the suite: the version comes from the target's identity, the document
// from the reader, and nothing is copied from either.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"jellyscale/tools/internal/livecontract"
	"jellyscale/tools/internal/probeclient"
)

// fetchContract reads the target's identity for its version, then the
// contract through the shared reader. Those two addresses — /api and
// /api/{version}/contract — are the well-known entry every client starts
// from; everything after them comes from the document itself.
func fetchContract(ctx context.Context, api *probeclient.Client) (*livecontract.Document, string, error) {
	got, err := api.Send(ctx, "GET", "/api", "", nil)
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
	doc, err := livecontract.Read(ctx, api.Target)
	if err != nil {
		return nil, "", err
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
