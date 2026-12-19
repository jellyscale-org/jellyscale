package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	servercontract "jellyscale/internal/contract"
)

// servedContract is the document GET /api/v1/contract answers, taken from
// the handler the server itself runs, so the hash of it is the hash of what a
// client downloads. The server needs no database to answer it, and its
// configuration does not change the document: it is joined from fragments
// built into the binary.
func servedContract() ([]byte, error) {
	server, err := servercontract.New(&servercontract.Dependencies{})
	if err != nil {
		return nil, err
	}
	server.Ready()
	return served(server, contractPath)
}

const contractPath = "/api/v1/contract"

// served makes one GET against the handler without a network, and returns the
// body of a 200 that is a JSON document. Any other answer is an error: a
// refusal's body, or an empty or broken one, must never be hashed as though it
// were the contract.
func served(handler http.Handler, path string) ([]byte, error) {
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
	return contractBody(path, result.Code, result.Body.Bytes())
}

// contractBody is the body of an answer to a GET of path, if the answer is a
// 200 with a JSON document, which is what the contract is. It is the one
// place that decides, for the in-process handler and a running server alike.
func contractBody(path string, status int, body []byte) ([]byte, error) {
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %d, not 200", path, status)
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("GET %s answered 200 with %d bytes that are not a JSON document", path, len(body))
	}
	return body, nil
}
