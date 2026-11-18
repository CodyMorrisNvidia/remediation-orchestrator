// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sharedresultstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/testresultstore/routes"
	v3 "github.com/dsx-ai-factory/remediation-orchestrator/validation/schemas/3.0.0"
)

// ErrNotConfigured is returned when a fitness decision is asked for and no
// shared result store is configured to decide it.
var ErrNotConfigured = errors.New("no shared result store is configured; configure the screentest module's shared_result_store_publisher")

// FitnessSubject is the unit a fitness decision judges and the members a
// member requirement judges it by, each a subject in turn.
type FitnessSubject struct {
	Target  v3.Target        `json:"target"`
	Members []FitnessSubject `json:"members,omitempty"`
}

// FitnessDecision is what a workflow keeps of a decision it asked for. A
// decision the store kept directly carries the record's id and its verdict; the
// record itself stays in the store. A decision requested through an envelope
// publication carries only the request's MessageID, since a reader decides it
// later.
type FitnessDecision struct {
	RecordID  string
	Verdict   string
	MessageID string
}

// FitnessRequestKind is the publication kind of a fitness request, and
// FitnessRequestSchemaVersion the version of its payload.
const (
	FitnessRequestKind          = "fitness_request"
	FitnessRequestSchemaVersion = "fitness-request/1"
)

// FitnessRequest asks a reader of the publication destination to decide the
// subject's fitness under the kept policy once DecideAfter has passed, by
// sending the policy reference and the subject to the store's fitness
// decisions endpoint. The buffer lets the subject's results reach the store
// before the decision reads them. The store validates the subject against the
// target definition of the policy's own schema version, so the request has no
// schema of its own.
type FitnessRequest struct {
	SchemaVersion string         `json:"schema_version"`
	MessageID     string         `json:"message_id"`
	CorrelationID string         `json:"correlation_id"`
	SentAt        string         `json:"sent_at"`
	DecideAfter   string         `json:"decide_after"`
	PolicyID      string         `json:"fitness_policy_schema_policy_id"`
	PolicyVersion string         `json:"fitness_policy_schema_policy_version"`
	Subject       FitnessSubject `json:"subject"`
}

// Configured reports whether the recorded configuration enables the shared
// result store, so a caller can refuse work that needs it before any effect.
func (p *Publisher) Configured(ctx workflow.Context) (bool, error) {
	config, err := p.configuration(ctx)
	if err != nil {
		return false, err
	}
	return config.Enabled, nil
}

// DecideFitness asks for a decision on the subject's fitness under the kept
// policy. With the envelope format, the posting URL is a publication
// destination rather than the store, so the request is published there as a
// fitness_request document for a reader to decide once delay has passed (see
// requestFitness). Otherwise the store decides now: it reads the evidence
// from the runs it holds, so only the policy reference and the subject are
// sent, and delay does not apply. That request goes through the HTTP module's
// own activity, which retries a failed connection; any answer but a kept
// decision fails it. The store keeps a record per request, so a request
// retried after its answer was lost keeps a second decision. That is
// harmless, since each decision is a point-in-time document, and the caller
// keeps the last.
func (p *Publisher) DecideFitness(ctx workflow.Context, policyID, policyVersion string, subject FitnessSubject, delay time.Duration) (FitnessDecision, error) {
	config, err := p.configuration(ctx)
	if err != nil {
		return FitnessDecision{}, err
	}
	if !config.Enabled {
		return FitnessDecision{}, ErrNotConfigured
	}
	if p.client == nil {
		return FitnessDecision{}, errors.New("shared result-store fitness decisions require the HTTP module")
	}
	if config.Config.publicationFormat() == "envelope" {
		return p.requestFitness(ctx, config, policyID, policyVersion, subject, delay)
	}
	endpoint, err := url.JoinPath(config.Config.BaseURL, routes.FitnessDecisionsPath)
	if err != nil {
		return FitnessDecision{}, fmt.Errorf("build shared result-store URL: %w", err)
	}
	var request struct {
		PolicyRef struct {
			PolicyID      string `json:"policy_id"`
			PolicyVersion string `json:"policy_version"`
		} `json:"policy_ref"`
		Subject FitnessSubject `json:"subject"`
	}
	request.PolicyRef.PolicyID, request.PolicyRef.PolicyVersion, request.Subject = policyID, policyVersion, subject
	body, err := json.Marshal(request)
	if err != nil {
		return FitnessDecision{}, fmt.Errorf("encode the fitness decision request: %w", err)
	}
	response, err := p.client.Post(ctx, endpoint, string(body), nil, config.Config.AuthProfile, "application/json", true)
	if err == nil && response == nil {
		err = errors.New("the HTTP module returned no response")
	}
	if err != nil {
		return FitnessDecision{}, fmt.Errorf("ask the shared result store for a fitness decision: %w", err)
	}
	if response.StatusCode != http.StatusCreated {
		var refusal struct {
			Error string `json:"error"`
		}
		message := fmt.Sprintf("shared result store refused the fitness decision with HTTP %d", response.StatusCode)
		if json.Unmarshal([]byte(response.Body), &refusal) == nil && refusal.Error != "" {
			message += ": " + refusal.Error
		}
		return FitnessDecision{}, errors.New(message)
	}
	var kept struct {
		RecordID string `json:"record_id"`
		Verdict  string `json:"fitness_verdict"`
	}
	// a 201 means the store kept the decision, so an answer missing these
	// fields means its response changed shape, not that nothing was kept
	if err = json.Unmarshal([]byte(response.Body), &kept); err != nil || kept.RecordID == "" || kept.Verdict == "" {
		return FitnessDecision{}, errors.New("shared result store kept a fitness decision, but its answer has no record_id or fitness_verdict to read")
	}
	return FitnessDecision{RecordID: kept.RecordID, Verdict: kept.Verdict}, nil
}

// requestFitness publishes a fitness_request document. Its message_id derives
// from the workflow run, the time it was sent and the subject's identifiers,
// all fixed on replay, so a retried publication repeats the same message_id
// while each subject a run asks about, at each time, gets its own. The
// correlation_id groups the requests of one run.
func (p *Publisher) requestFitness(ctx workflow.Context, config workflowConfig, policyID, policyVersion string, subject FitnessSubject, delay time.Duration) (FitnessDecision, error) {
	if delay < 0 {
		return FitnessDecision{}, fmt.Errorf("fitness request delay %s is negative", delay)
	}
	runNamespace, err := uuid.Parse(workflow.GetInfo(ctx).WorkflowExecution.RunID)
	if err != nil || runNamespace == uuid.Nil {
		return FitnessDecision{}, errors.New("a fitness request requires a nonzero workflow run UUID")
	}
	sentAt := workflow.Now(ctx).UTC()
	sent := sentAt.Format(time.RFC3339Nano)
	request := FitnessRequest{
		SchemaVersion: FitnessRequestSchemaVersion,
		MessageID:     uuid.NewSHA1(runNamespace, []byte("maestro/fitness-request/"+sent+"/"+subjectKey(subject.Target))).String(),
		CorrelationID: uuid.NewSHA1(runNamespace, []byte("maestro/fitness-request")).String(),
		SentAt:        sent,
		DecideAfter:   sentAt.Add(delay).Format(time.RFC3339Nano),
		PolicyID:      policyID,
		PolicyVersion: policyVersion,
		Subject:       subject,
	}
	document, err := json.Marshal(request)
	if err != nil {
		return FitnessDecision{}, fmt.Errorf("encode the fitness request: %w", err)
	}
	args := publicationArgs(config.Config, FitnessRequestKind, "message_id", nil, nil)
	args.Inline = string(document)
	if _, err = p.publishFn(ctx, args).Get(ctx); err != nil {
		return FitnessDecision{}, fmt.Errorf("publish the fitness request: %w", err)
	}
	return FitnessDecision{MessageID: request.MessageID}, nil
}

// subjectKey names a target by its type and every identifier it carries, in order.
func subjectKey(target v3.Target) string {
	key := target.TargetType
	for _, identifier := range target.TargetIdentifiers {
		key += "/" + identifier.TargetIDType + ":" + identifier.TargetID
	}
	return key
}
