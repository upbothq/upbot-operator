package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/upbothq/upbot-go-sdk"
)

// upbotRequest calls an endpoint the SDK has no method for yet, with the SDK's server, headers and
// HTTP client. A status of 300 or more is returned as an error with the response body.
func upbotRequest(ctx context.Context, api *upbot.APIClient, method, path string, payload any) (*http.Response, []byte, error) {
	cfg := api.GetConfig()
	base, err := cfg.ServerURLWithContext(ctx, "MonitorManagementAPIService.UpdateTheSpecifiedResourceInStorage")
	if err != nil {
		return nil, nil, err
	}

	var reader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, err
		}
		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(base, "/")+path, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.UserAgent != "" {
		req.Header.Set("User-Agent", cfg.UserAgent)
	}
	for name, value := range cfg.DefaultHeader {
		req.Header.Set(name, value)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp, nil, err
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return resp, body, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, body)
	}
	return resp, body, nil
}
