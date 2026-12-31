package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
)

type resultOwnerClient struct {
	endpoint, token string
	participant     string
	claim           string
	allowAccepted   bool
	client          *http.Client
}

type resultHTTPStatus int

func (resultHTTPStatus) Error() string { return "API operation rejected" }

// request accepts 200 OK, 201 Created (for POST), and optional 202 Accepted.
func (c resultOwnerClient) request(method, path, key string, body, result any, raw ...*[]byte) error {
	response, err := c.do(method, path, key, body)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	return decodeResultResponse(response, method, key, c.allowAccepted, result, raw)
}

func (c resultOwnerClient) do(method, path, key string, body any) (*http.Response, error) {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	// The dedicated HTTP client bounds the entire exchange, including the body.
	req, err := http.NewRequestWithContext(context.Background(), method, c.endpoint+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.participant != "" {
		req.Header.Set("X-Artel-Participant", c.participant)
	}
	if c.claim != "" {
		req.Header.Set("X-Artel-Claim", c.claim)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	// #nosec G704 -- Numeric loopback endpoint validated before constructing client; no proxy or redirects.
	response, err := c.client.Do(req)
	if err != nil {
		if key != "" {
			return nil, fmt.Errorf("local API unavailable; outcome unknown; retry with --request-id %s", key)
		}
		return nil, errors.New("local API unavailable")
	}
	return response, nil
}

func decodeResultResponse(response *http.Response, method, key string, allowAccepted bool, result any, raw []*[]byte) error {
	if method == http.MethodPost && key != "" && response.StatusCode >= 500 && response.StatusCode <= 599 {
		return fmt.Errorf("API server error; outcome unknown; retry with --request-id %s", key)
	}
	validStatus := response.StatusCode == http.StatusOK || method == http.MethodPost && (response.StatusCode == http.StatusCreated || allowAccepted && response.StatusCode == http.StatusAccepted)
	invalidResponse := func() error {
		if key != "" && validStatus {
			return fmt.Errorf("invalid API response; outcome unknown; retry with --request-id %s", key)
		}
		return errors.New("invalid API response")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024+1))
	if err != nil || len(data) > 4*1024*1024 {
		return invalidResponse()
	}
	if !validStatus {
		return resultHTTPStatus(response.StatusCode)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(result); err != nil || decoder.Decode(new(any)) != io.EOF {
		return invalidResponse()
	}
	if len(raw) == 1 {
		*raw[0] = bytes.Clone(data)
	}
	return nil
}

func resultFail(errOut io.Writer, command string, code int, message string) int {
	// #nosec G705 -- Fixed local diagnostic; never carries credentials or raw findings.
	_, _ = fmt.Fprintln(errOut, "artelctl "+command+":", message)
	return code
}

func printCommittedResult(out, errOut io.Writer, command, text, id, key string) int {
	if printOutput(out, text) != 0 {
		return resultFail(errOut, command, 1, "operation committed with ID "+id+
			"; could not write stdout; retry with --request-id "+key)
	}
	return 0
}

func validResultArgumentText(value string, max int, required bool) bool {
	return utf8.ValidString(value) && len(value) <= max && !strings.ContainsRune(value, 0) && (!required || strings.TrimSpace(value) != "")
}

func resultKey(value string) (string, error) {
	if value == "" {
		value = uuid.NewV4().String()
	}
	if !validCanonicalID(value) {
		return "", errors.New("invalid request-id")
	}
	return value, nil
}

func newResultClient(endpoint, tokenPath string) (resultOwnerClient, error) {
	paths, err := local.Resolve("", tokenPath)
	if err != nil {
		return resultOwnerClient{}, errors.New("local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return resultOwnerClient{}, errors.New("owner credential unavailable or unsafe")
	}
	connection, err := discoverDaemon(endpoint)
	if err != nil {
		return resultOwnerClient{}, err
	}
	return newAuthenticatedClient(connection, token), nil
}

func newAuthenticatedClient(connection local.DaemonConnection, token string) resultOwnerClient {
	return resultOwnerClient{endpoint: connection.Endpoint(), token: token, client: connection.HTTPClient(5 * time.Second)}
}

func closeResultClient(client resultOwnerClient) {
	client.client.CloseIdleConnections()
}
