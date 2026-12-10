package client

import (
	"encoding/json"
	"errors"
	"net/http"
)

// accountAccessLockedCode is the code the API sends with a 403 for an account
// under review, in the OAuth "error" field or the first entry of "errors".
const accountAccessLockedCode = "account_access_locked"

// maxLockBodyBytes bounds how much of a 403 body is read to look for the lock.
const maxLockBodyBytes = 64 << 10

// IsAccountAccessLocked reports whether err is the API refusing an account
// that Customer.io has under review. Only Customer.io staff can lift it.
func IsAccountAccessLocked(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		return false
	}
	var body struct {
		Error  json.RawMessage `json:"error"`
		Errors []struct {
			Code json.RawMessage `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(apiErr.Body, &body) != nil {
		return false
	}
	if jsonStringIs(body.Error, accountAccessLockedCode) {
		return true
	}
	return len(body.Errors) > 0 && jsonStringIs(body.Errors[0].Code, accountAccessLockedCode)
}

func jsonStringIs(raw json.RawMessage, want string) bool {
	var s string
	return json.Unmarshal(raw, &s) == nil && s == want
}
