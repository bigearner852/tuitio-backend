// Package rpc is a minimal Soroban RPC client covering exactly the calls the
// indexer needs: getEvents and getLatestLedger.
package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Client struct {
	url           string
	http          *http.Client
	credentialsMu sync.RWMutex
	credentials   []string
}

func New(url string) *Client {
	return &Client{
		url:  url,
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) SetHTTPClient(client *http.Client) {
	c.http = client
}

func (c *Client) SetCredentials(credentials []string) {
	c.credentialsMu.Lock()
	c.credentials = append([]string(nil), credentials...)
	c.credentialsMu.Unlock()
}

func (c *Client) credential() string {
	c.credentialsMu.RLock()
	defer c.credentialsMu.RUnlock()
	if len(c.credentials) == 0 {
		return ""
	}
	return c.credentials[0]
}

type rpcRequest struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      int       `json:"id"`
	Method  string    `json:"method"`
	Params  rpcParams `json:"params"`
}

type rpcParams struct {
	StartLedger uint32        `json:"startLedger"`
	Filters     []EventFilter `json:"filters,omitempty"`
	Limit       uint32        `json:"limit,omitempty"`
}

type EventFilter struct {
	Type        string   `json:"type"`
	ContractIDs []string `json:"contractIds,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// RangeError reports that the requested startLedger fell outside the window
// of history the RPC still retains. The indexer recovers by skipping its
// cursor forward to Oldest, which loses the events in between.
type RangeError struct {
	Oldest uint32
	Newest uint32
	msg    string
}

func (e *RangeError) Error() string { return e.msg }

// rangeRe matches the retention window the RPC reports, e.g.
// "startLedger must be within the ledger range: 4674323 - 4795282".
var rangeRe = regexp.MustCompile(`ledger range:\s*(\d+)\s*-\s*(\d+)`)

// asRangeError converts an RPC error into a RangeError when it reports a
// retention window, so callers can recover instead of retrying forever.
func asRangeError(e *rpcError) error {
	m := rangeRe.FindStringSubmatch(e.Message)
	if m == nil {
		return e
	}
	oldest, err1 := strconv.ParseUint(m[1], 10, 32)
	newest, err2 := strconv.ParseUint(m[2], 10, 32)
	if err1 != nil || err2 != nil {
		return e
	}
	return &RangeError{
		Oldest: uint32(oldest),
		Newest: uint32(newest),
		msg:    e.Error(),
	}
}

// Event is one contract event as returned by getEvents.
type Event struct {
	ID             string   `json:"id"`
	Type           string   `json:"type"`
	Ledger         uint32   `json:"ledger"`
	LedgerClosedAt string   `json:"ledgerClosedAt"`
	ContractID     string   `json:"contractId"`
	Topic          []string `json:"topic"`
	Value          string   `json:"value"`
	TxHash         string   `json:"txHash"`
}

type getEventsResult struct {
	Events       []Event `json:"events"`
	LatestLedger uint32  `json:"latestLedger"`
	Cursor       string  `json:"cursor"`
}

type getLatestLedgerResult struct {
	ID string `json:"id"`
	// Some RPC builds report the tip as "latestLedger", others as "sequence".
	LatestLedger uint32 `json:"latestLedger"`
	Sequence     uint32 `json:"sequence"`
}

func (c *Client) call(ctx context.Context, method string, params rpcParams, out any) error {
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if credential := c.credential(); credential != "" {
		if strings.HasPrefix(strings.ToLower(credential), "bearer ") ||
			strings.HasPrefix(strings.ToLower(credential), "basic ") {
			req.Header.Set("Authorization", credential)
		} else {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("post %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()

	var parsed rpcResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return fmt.Errorf("decode %s response: %w", method, err)
	}
	if parsed.Error != nil {
		return asRangeError(parsed.Error)
	}
	if err := json.Unmarshal(parsed.Result, out); err != nil {
		return fmt.Errorf("unmarshal %s result: %w", method, err)
	}
	return nil
}

// LatestLedger returns the current chain tip.
func (c *Client) LatestLedger(ctx context.Context) (uint32, error) {
	var res getLatestLedgerResult
	if err := c.call(ctx, "getLatestLedger", rpcParams{}, &res); err != nil {
		return 0, err
	}
	if res.LatestLedger != 0 {
		return res.LatestLedger, nil
	}
	return res.Sequence, nil
}

// Ping reports whether the Soroban RPC endpoint is reachable and answering
// JSON-RPC calls, independent of whether the database behind the API is up.
// It reuses getLatestLedger — the cheapest call the client already makes —
// rather than adding a second RPC method just to probe liveness.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.LatestLedger(ctx)
	return err
}

// Events returns contract events for the two Tuitio contracts starting at
// startLedger. The RPC caps the ledger span per request, so callers page by
// advancing startLedger past the highest ledger seen.
func (c *Client) Events(ctx context.Context, startLedger uint32, contracts []string) ([]Event, uint32, error) {
	var res getEventsResult
	params := rpcParams{
		StartLedger: startLedger,
		Filters:     []EventFilter{{Type: "contract", ContractIDs: contracts}},
		Limit:       100,
	}
	if err := c.call(ctx, "getEvents", params, &res); err != nil {
		return nil, 0, err
	}
	return res.Events, res.LatestLedger, nil
}
