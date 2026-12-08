// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package paging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wso2-open-operations/cs-tools/integrations/csm-notification-service/internal/apierror"
)

// A CRE case chain is for a case nobody has answered yet: it starts only
// while the case's Response SLA clock is still running. A case converted to a
// security report sends case.created again, and a severity change starts a
// new chain; on a case an engineer has already answered, either used to call
// the whole ladder again (seen on prod, 2026-12-08: 10 calls up to LEVEL_4 on
// a case answered 25 minutes earlier). Only the Response clock is read, never
// the workaround or resolution clock. The SRE ladder, the SME page and
// incidents are not checked.

// responseSLATimeout bounds the lookup, so a slow entity-service delays a
// chain by seconds at most; a lookup that times out pages.
const responseSLATimeout = 5 * time.Second

// responseSLAChecker says whether a case's Response SLA is already met.
type responseSLAChecker interface {
	ResponseSLAMet(ctx context.Context, caseID string) (bool, error)
}

// WithResponseSLACheck has the CRE ladder start a case chain only while the
// case's Response SLA is still running. Nil leaves the check off: every case
// chain starts as before.
func (e *Engine) WithResponseSLACheck(c responseSLAChecker) *Engine {
	e.responseSLACheck = c
	return e
}

// responseSLAMet reports whether t is a CRE case chain whose Response SLA is
// already met, so the chain must not start. Anything else -- another ladder,
// an incident, no checker, a failed lookup -- is false, and the chain starts
// as before: a call too many beats a call missed.
func (e *Engine) responseSLAMet(ctx context.Context, t Trigger) bool {
	if e.responseSLACheck == nil || e.cfg.Kind != LadderCRE || !t.isCase() {
		return false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, responseSLATimeout)
	defer cancel()
	met, err := e.responseSLACheck.ResponseSLAMet(lookupCtx, t.IncidentID)
	if err != nil {
		// The status, else the error's type: never its text, which for a
		// token failure carries the token endpoint's answer.
		attrs := []any{"incidentId", t.IncidentID, "ladder", ladderName(e.cfg.Kind), "trigger", string(t.Kind)}
		var ae *apierror.Error
		if errors.As(err, &ae) {
			attrs = append(attrs, "status", ae.StatusCode)
		} else {
			attrs = append(attrs, "errKind", fmt.Sprintf("%T", err))
		}
		slog.WarnContext(ctx, "escalation: could not read the case's Response SLA; paging as usual", attrs...)
		return false
	}
	if met {
		slog.InfoContext(ctx, "escalation: response SLA already met; no chain",
			"incidentId", t.IncidentID, "ladder", ladderName(e.cfg.Kind), "priority", t.Priority,
			"trigger", string(t.Kind))
	}
	return met
}

// chainRunning reports whether this ladder runs a chain for the case now.
func (e *Engine) chainRunning(ctx context.Context, caseID string) (bool, error) {
	st, found, err := e.store.Get(ctx, caseID)
	if err != nil {
		return false, fmt.Errorf("escalation: load ladder for case %s: %w", caseID, err)
	}
	return found && st.Cancelled == nil, nil
}

// responseClockState is the part of GET /sla-status/clock-state this check
// reads.
type responseClockState struct {
	Found bool   `json:"found"`
	Stage string `json:"stage"`
}

// ResponseSLAMet reads the case's Response clock from entity-service (GET
// /sla-status/clock-state, target response: the most recently started
// Response clock on the case, active or not) and reports whether it is
// finished: ACHIEVED (an engineer's public reply) or COMPLETED. A running,
// paused, breached or cancelled clock, or none at all, is not met.
func (c *EntityClient) ResponseSLAMet(ctx context.Context, caseID string) (bool, error) {
	q := url.Values{}
	q.Set("workItemId", caseID)
	q.Set("target", "response")
	raw, err := c.do(ctx, http.MethodGet, "/sla-status/clock-state?"+q.Encode(), nil)
	if err != nil {
		// Keep the status, drop the body, as SMEGitIssueStatus does: the
		// error is logged, and a body is not for logs.
		var ae *apierror.Error
		if errors.As(err, &ae) {
			return false, &apierror.Error{StatusCode: ae.StatusCode}
		}
		return false, err
	}
	var st responseClockState
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, fmt.Errorf("escalation: decode response clock state: %w", err)
	}
	if !st.Found {
		return false, nil
	}
	switch strings.ToUpper(strings.TrimSpace(st.Stage)) {
	case "ACHIEVED", "COMPLETED":
		return true, nil
	}
	return false, nil
}
