package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
)

// Flex cost confirmation. The server asks for confirmation only on a send that
// charges a Flex wallet, and only when the request opts in with
// confirmCostHeader, so every other request and every other account is
// unaffected. A refused send answers 428 cost_confirmation_required with its
// cost and a signed quote; the caller approves that one send by sending the
// quote back in acceptQuoteHeader. A send that went ahead reports its cost in
// sendCostHeader.
const (
	confirmCostHeader = "X-CIO-Confirm-Cost"
	acceptQuoteHeader = "X-CIO-Accept-Quote"
	sendCostHeader    = "X-CIO-Send-Cost"
)

var (
	costMu       sync.Mutex
	costQuote    string
	sendCost     int64
	sendCostSeen bool
)

// quotePattern is the shape of a quote the server issues: dot-separated
// fields of letters, digits, '-' and '_'.
var quotePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,512}$`)

// ValidQuote reports whether quote could be one the server issued, so a
// malformed --accept-quote is refused before it reaches a request header.
func ValidQuote(quote string) bool {
	return quotePattern.MatchString(quote)
}

// SetAcceptQuote records the quote the user approved with --accept-quote, for
// every request this invocation sends. Called once in the root PersistentPreRunE.
func SetAcceptQuote(quote string) {
	costMu.Lock()
	defer costMu.Unlock()
	costQuote = quote
}

// setCostHeaders asks the server to hold any send that charges a Flex wallet
// until the user approves its cost, and carries the quote they approved.
func setCostHeaders(req *http.Request) {
	costMu.Lock()
	defer costMu.Unlock()
	req.Header.Set(confirmCostHeader, "1")
	if costQuote != "" {
		req.Header.Set(acceptQuoteHeader, costQuote)
	}
}

// CostConfirmation is a send the server held until the user approves its cost.
type CostConfirmation struct {
	CostCents int64
	Cost      string
	// Message is the server's explanation of the hold, which the CLI prints as
	// written so the wording lives in one place.
	Message string
	Quote   string
	Meta    map[string]any
}

// ParseCostConfirmation reads a 428 cost_confirmation_required, reporting
// false for any other error or one without a quote.
func ParseCostConfirmation(apiErr *APIError) (*CostConfirmation, bool) {
	var body struct {
		Errors []struct {
			Code   string         `json:"code"`
			Detail string         `json:"detail"`
			Meta   map[string]any `json:"meta"`
		} `json:"errors"`
	}
	if json.Unmarshal(apiErr.Body, &body) != nil || len(body.Errors) == 0 || body.Errors[0].Code != "cost_confirmation_required" {
		return nil, false
	}
	meta := body.Errors[0].Meta
	quote, _ := meta["quote"].(string)
	cents, ok := meta["cost_cents"].(float64)
	if quote == "" || !ok || cents < 0 {
		return nil, false
	}
	c := &CostConfirmation{CostCents: int64(cents), Quote: quote, Message: body.Errors[0].Detail, Meta: meta}
	c.Cost, _ = meta["cost"].(string)
	if c.Cost == "" {
		c.Cost = FormatCents(c.CostCents)
	}
	return c, true
}

func recordSendCost(h http.Header) {
	v := h.Get(sendCostHeader)
	if v == "" {
		return
	}
	cents, err := strconv.ParseInt(v, 10, 64)
	if err != nil || cents < 0 {
		return
	}
	costMu.Lock()
	defer costMu.Unlock()
	sendCost += cents
	sendCostSeen = true
}

// TakeSendCost returns the cost in cents of the Flex sends this invocation
// started, and whether any was reported, then forgets it.
func TakeSendCost() (int64, bool) {
	costMu.Lock()
	defer costMu.Unlock()
	cents, seen := sendCost, sendCostSeen
	sendCost, sendCostSeen = 0, false
	return cents, seen
}

// FormatCents formats a non-negative number of cents as dollars, like $4.20.
func FormatCents(cents int64) string {
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}
