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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A CRE case chain starts only while the case's Response SLA is still
// running. Seen on prod (2026-12-08): an S1 case answered at 12:05 was
// converted to a security report at 12:30, the conversion sent case.created
// again, and a fresh chain placed 10 calls up to LEVEL_4 for a case whose
// Response SLA had been met 25 minutes earlier.

// fakeResponseSLA answers ResponseSLAMet and records which cases it was
// asked about.
type fakeResponseSLA struct {
	met   bool
	err   error
	asked []string
}

func (f *fakeResponseSLA) ResponseSLAMet(_ context.Context, caseID string) (bool, error) {
	f.asked = append(f.asked, caseID)
	return f.met, f.err
}

// creWithResponseSLA is a CRE ladder engine that checks the Response SLA
// through sla.
func creWithResponseSLA(store *memStore, sla *fakeResponseSLA) *Engine {
	return ladderEngine(LadderCRE, &fakeChat{}, store).WithResponseSLACheck(sla)
}

// A new case whose Response SLA is already met gets no chain; one whose
// Response SLA is still running is paged as before.
func TestResponseSLA_NewCaseChainOnlyWhileResponseIsRunning(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		met   bool
		paged bool
	}{
		{"response SLA met", true, false},
		{"response SLA running", false, true},
	} {
		store := newMemStore()
		sla := &fakeResponseSLA{met: tc.met}
		if err := creWithResponseSLA(store, sla).Handle(ctx, caseCreated(t, "Atlas", "CRITICAL")); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, found, _ := store.Get(ctx, testIncidentID); found != tc.paged {
			t.Errorf("%s: chain=%v, want %v", tc.name, found, tc.paged)
		}
		if len(sla.asked) != 1 || sla.asked[0] != testIncidentID {
			t.Errorf("%s: Response SLA asked for %v, want once for the case", tc.name, sla.asked)
		}
	}
}

// The prod path: a case converted to a security report arrives as a
// security report's case.created. Its Response SLA was met before the
// conversion, so nobody is called.
func TestResponseSLA_ConvertedSecurityReportAlreadyAnsweredIsNotPaged(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	if err := creWithResponseSLA(store, &fakeResponseSLA{met: true}).Handle(ctx, securityReportCreated(t, "Atlas")); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.Get(ctx, testIncidentID); found {
		t.Fatal("a security report whose Response SLA was already met started a chain")
	}
}

// A lookup that fails pages as before: a call too many beats a call missed.
func TestResponseSLA_LookupFailurePages(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	sla := &fakeResponseSLA{met: true, err: errors.New("entity-service unavailable")}
	if err := creWithResponseSLA(store, sla).Handle(ctx, caseCreated(t, "Atlas", "CRITICAL")); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.Get(ctx, testIncidentID); !found {
		t.Fatal("a failed Response SLA lookup left the case unpaged")
	}
}

// A redelivered case.created for a chain already running is handed to
// schedule as before (which resumes that chain), whatever the Response SLA
// says now: the check only stops a chain from starting.
func TestResponseSLA_RedeliveryKeepsTheRunningChain(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	sla := &fakeResponseSLA{}
	cre := creWithResponseSLA(store, sla)
	if err := cre.Handle(ctx, caseCreated(t, "Atlas", "CRITICAL")); err != nil {
		t.Fatal(err)
	}
	first, found, _ := store.Get(ctx, testIncidentID)
	if !found {
		t.Fatal("no chain for an unanswered case")
	}
	sla.met = true
	if err := cre.Handle(ctx, caseCreated(t, "Atlas", "CRITICAL")); err != nil {
		t.Fatal(err)
	}
	st, found, _ := store.Get(ctx, testIncidentID)
	if !found || !st.Plan.Trigger.At.Equal(first.Plan.Trigger.At) {
		t.Fatal("a redelivered case.created dropped or replaced the running chain")
	}
	if len(sla.asked) != 1 {
		t.Fatalf("the redelivery asked for the Response SLA (%d asks); a running chain must go to schedule", len(sla.asked))
	}
}

// A severity raise on a case whose Response SLA is met starts no new chain,
// and leaves whatever chain is running as it was. Still running, the raise
// replaces the chain as before.
func TestResponseSLA_SeverityRaise(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		met          bool
		wantPriority string
	}{
		{"response SLA met: the S3 chain carries on", true, "P3"},
		{"response SLA running: the S1 chain replaces it", false, "P1"},
	} {
		store := newMemStore()
		sla := &fakeResponseSLA{}
		cre := creWithResponseSLA(store, sla)
		cre.cfg.Ladder.Start.Priorities = []string{"S0", "S1", "S2", "S3"}
		if err := cre.Handle(ctx, caseCreated(t, "Atlas", "MEDIUM")); err != nil {
			t.Fatal(err)
		}
		sla.met = tc.met
		if err := cre.Handle(ctx, severityChanged(t, "MEDIUM", "CRITICAL")); err != nil {
			t.Fatal(err)
		}
		st, found, _ := store.Get(ctx, testIncidentID)
		if !found || NormalisePriority(st.Plan.Trigger.Priority) != tc.wantPriority {
			t.Errorf("%s: chain found=%v at %q; want %s", tc.name, found, st.Plan.Trigger.Priority, tc.wantPriority)
		}
	}
}

// A severity raise on an answered case with no chain running starts none.
func TestResponseSLA_SeverityRaiseOnAStoppedCase(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	cre := creWithResponseSLA(store, &fakeResponseSLA{met: true})
	if err := cre.Handle(ctx, severityChanged(t, "MEDIUM", "CRITICAL")); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.Get(ctx, testIncidentID); found {
		t.Fatal("a raise on a case whose Response SLA is met started a chain")
	}
}

// Only the CRE case chain is checked: the SRE ladder pages an S0 case as
// before, and never asks.
func TestResponseSLA_SRELadderIsNotChecked(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	sla := &fakeResponseSLA{met: true}
	sre := ladderEngine(LadderSRE, &fakeChat{}, store).WithResponseSLACheck(sla)
	if err := sre.Handle(ctx, caseCreated(t, "Atlas", "CATASTROPHIC")); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.Get(ctx, testIncidentID); !found {
		t.Fatal("the SRE ladder stopped paging an S0 case")
	}
	if len(sla.asked) != 0 {
		t.Fatalf("the SRE ladder asked for the Response SLA: %v", sla.asked)
	}
}

// An incident is not a case: the CRE engine handles it exactly as without
// the check, and never asks.
func TestResponseSLA_IncidentIsNotChecked(t *testing.T) {
	ctx := context.Background()
	plain, checked := newMemStore(), newMemStore()
	if err := ladderEngine(LadderCRE, &fakeChat{}, plain).Handle(ctx, created(t, "Apollo", "HIGH")); err != nil {
		t.Fatal(err)
	}
	sla := &fakeResponseSLA{met: true}
	if err := creWithResponseSLA(checked, sla).Handle(ctx, created(t, "Apollo", "HIGH")); err != nil {
		t.Fatal(err)
	}
	_, want, _ := plain.Get(ctx, testIncidentID)
	if _, got, _ := checked.Get(ctx, testIncidentID); got != want {
		t.Fatalf("incident chain=%v with the check, %v without", got, want)
	}
	if len(sla.asked) != 0 {
		t.Fatalf("an incident asked for the Response SLA: %v", sla.asked)
	}
}

// ResponseSLAMet reads the case's Response clock -- never the workaround or
// resolution clock -- from GET /sla-status/clock-state, and counts only a
// finished clock as met.
func TestEntityClient_ResponseSLAMet(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenSrv.Close()
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		met     bool
		wantErr bool
	}{
		{"achieved", http.StatusOK, `{"found":true,"stage":"ACHIEVED","isActive":false}`, true, false},
		{"completed", http.StatusOK, `{"found":true,"stage":"COMPLETED","isActive":false}`, true, false},
		{"lower case stage", http.StatusOK, `{"found":true,"stage":"achieved"}`, true, false},
		{"still running", http.StatusOK, `{"found":true,"stage":"IN_PROGRESS","isActive":true}`, false, false},
		{"breached, never answered", http.StatusOK, `{"found":true,"stage":"BREACHED","hasBreached":true}`, false, false},
		{"cancelled", http.StatusOK, `{"found":true,"stage":"CANCELLED"}`, false, false},
		{"no response clock", http.StatusOK, `{"found":false}`, false, false},
		{"server error", http.StatusInternalServerError, `{"message":"boom"}`, false, true},
		{"unreadable body", http.StatusOK, `not json`, false, true},
	} {
		var gotPath, gotCase, gotTarget string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotCase = r.URL.Query().Get("workItemId")
			gotTarget = r.URL.Query().Get("target")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c := NewEntityClient(EntityConfig{BaseURL: srv.URL, TokenURL: tokenSrv.URL, ClientID: "c", ClientSecret: "s"})
		met, err := c.ResponseSLAMet(context.Background(), testIncidentID)
		srv.Close()
		if (err != nil) != tc.wantErr || met != tc.met {
			t.Errorf("%s: met=%v err=%v; want met=%v err=%v", tc.name, met, err, tc.met, tc.wantErr)
		}
		if gotPath != "/sla-status/clock-state" || gotCase != testIncidentID || gotTarget != "response" {
			t.Errorf("%s: asked %s workItemId=%q target=%q; want /sla-status/clock-state for the case's response clock",
				tc.name, gotPath, gotCase, gotTarget)
		}
	}
}
