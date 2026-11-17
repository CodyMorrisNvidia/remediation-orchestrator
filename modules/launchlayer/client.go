// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package launchlayer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
)

type tokenSource interface {
	Token(context.Context) (string, error)
}

const maxResponseBytes = 1 << 20

var (
	resourceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,255}$`)
	vpcName    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)
)

type apiClient struct {
	cfg    ModuleConfig
	http   *http.Client
	tokens tokenSource
}

func newAPIClient(cfg ModuleConfig, tokens tokenSource, timeout time.Duration) *apiClient {
	return &apiClient{cfg: cfg, tokens: tokens, http: &http.Client{
		Timeout: timeout,
		// Redirects could replay an authenticated mutation or expose its bearer token.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type apiError struct{ status int }

func (e *apiError) Error() string { return fmt.Sprintf("LaunchLayer returned HTTP %d", e.status) }

func (c *apiClient) request(ctx context.Context, base, method, path string, query url.Values, input, output any) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return errors.New("encode LaunchLayer request")
		}
		body = bytes.NewReader(encoded)
	}
	endpoint := strings.TrimRight(base, "/") + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("construct LaunchLayer request")
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		// Token endpoint errors can include response bodies containing credentials.
		return errors.New("acquire LaunchLayer SSA token")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("LaunchLayer transport failed; mutation outcome may be unknown: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &apiError{status: response.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return errors.New("LaunchLayer response unreadable or exceeds 1 MiB; mutation outcome may be unknown")
	}
	if err := json.Unmarshal(data, output); err != nil {
		return errors.New("decode LaunchLayer response; mutation outcome may be unknown")
	}
	return nil
}

func classifyError(err error) error {
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.status >= 300 && apiErr.status < 500 && apiErr.status != 408 && apiErr.status != 429 {
		return temporal.NewNonRetryableApplicationError(apiErr.Error(), "launchlayer_request_rejected", nil)
	}
	return err
}

type owner struct {
	OrgID    string `json:"org_id"`
	UserID   string `json:"user_id,omitempty"`
	Username string `json:"username,omitempty"`
}

type peering struct {
	ID     string `json:"peering_id"`
	VPCID  string `json:"vpc_id"`
	Status string `json:"status"`
}

type vpc struct {
	ID         string    `json:"id"`
	OrgID      string    `json:"org_id"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Status     string    `json:"status"`
	PeeredWith []peering `json:"peered_with"`
}

func (c *apiClient) getVPC(ctx context.Context, id string) (*vpc, error) {
	if !resourceID.MatchString(id) {
		return nil, invalid("invalid VPC ID")
	}
	var value vpc
	if err := c.request(ctx, c.cfg.VPCURL, http.MethodGet, "/v1/vpcs/"+id, nil, nil, &value); err != nil {
		return nil, err
	}
	if value.ID != id || value.OrgID != c.cfg.OrgID {
		return nil, invalid("VPC identity or organization does not match configuration")
	}
	return &value, nil
}

func (c *apiClient) ensureVPC(ctx context.Context, name string) (*vpc, error) {
	if !vpcName.MatchString(name) {
		return nil, invalid("VPC name must be an RFC 1123 label of 2 to 63 characters")
	}
	find := func() (*vpc, error) {
		var list struct {
			VPCs []vpc `json:"vpcs"`
		}
		if err := c.request(ctx, c.cfg.VPCURL, http.MethodGet, "/v1/vpcs", url.Values{"org_id": {c.cfg.OrgID}}, nil, &list); err != nil {
			return nil, err
		}
		var match *vpc
		for _, item := range list.VPCs {
			if item.Name != name {
				continue
			}
			if match != nil || item.ID == "" || item.OrgID != c.cfg.OrgID || item.Type != "BARE_METAL" || item.Status == "DELETING" || item.Status == "DELETED" {
				return nil, invalid("existing VPC conflicts with requested name, organization, type, or lifecycle")
			}
			value := item
			match = &value
		}
		return match, nil
	}
	if existing, err := find(); err != nil || existing != nil {
		return existing, err
	}
	input := struct {
		Name  string `json:"vpc_name"`
		Type  string `json:"vpc_type"`
		Owner owner  `json:"owner"`
	}{Name: name, Type: "BARE_METAL", Owner: owner{OrgID: c.cfg.OrgID}}
	var created vpc
	err := c.request(ctx, c.cfg.VPCURL, http.MethodPost, "/v1/vpcs", nil, input, &created)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.status == http.StatusConflict {
		existing, lookupErr := find()
		if lookupErr != nil {
			return nil, lookupErr
		}
		if existing != nil {
			return existing, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if created.ID == "" || created.OrgID != c.cfg.OrgID || created.Name != name || created.Type != "BARE_METAL" {
		return nil, invalid("created VPC does not match requested identity")
	}
	return &created, nil
}

func invalid(message string) error {
	return temporal.NewNonRetryableApplicationError(message, "launchlayer_invalid_request", nil)
}
