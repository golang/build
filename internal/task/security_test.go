// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package task

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/build/gerrit"
	wf "golang.org/x/build/internal/workflow"
	"golang.org/x/build/internal/workflowtest"
	"golang.org/x/build/relmeta"
)

const clBase = "https://go-internal-review.git.corp.google.com/c/"

func manualPatch() *relmeta.SecurityPatch {
	return &relmeta.SecurityPatch{
		ID:          1,
		Changelists: []string{clBase + "go/+/1", clBase + "go/+/2", clBase + "net/+/3"},
		Symbols:     []string{"net/http.Transport.RoundTrip", "golang.org/x/mod/modfile.Parse"},
		DeploymentMap: map[string]string{
			clBase + "go/+/1":  "go:public",
			clBase + "go/+/2":  "go:internal-release-branch.go1.25.1",
			clBase + "net/+/3": "net:public",
		},
	}
}

func TestCheckDeploymentMap(t *testing.T) {
	branches := []string{"public", "internal-release-branch.go1.25.1"}
	for _, tc := range []struct {
		name    string
		patch   func() *relmeta.SecurityPatch
		project string
		wantErr string
	}{
		{"non_manual", func() *relmeta.SecurityPatch { return &relmeta.SecurityPatch{Changelists: []string{clBase + "go/+/1"}} }, "go", ""},
		{"congruent_go", manualPatch, "go", ""},
		{"congruent_net", manualPatch, "net", ""},
		{"missing_entry", func() *relmeta.SecurityPatch {
			p := manualPatch()
			delete(p.DeploymentMap, clBase+"go/+/2")
			return p
		}, "go", "missing from the deployment map"},
		{"unknown_branch", func() *relmeta.SecurityPatch {
			p := manualPatch()
			p.DeploymentMap[clBase+"go/+/2"] = "go:internal-release-branch.go1.24.9"
			return p
		}, "go", "want one of"},
		{"malformed_deployment", func() *relmeta.SecurityPatch {
			p := manualPatch()
			p.DeploymentMap[clBase+"go/+/2"] = "public"
			return p
		}, "go", "want <project>:<branch>"},
		{"foreign_project_branch_ignored", func() *relmeta.SecurityPatch {
			p := manualPatch()
			p.DeploymentMap[clBase+"go/+/2"] = "go:internal-release-branch.go1.24.9"
			return p
		}, "net", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckDeploymentMap(tc.patch(), tc.project, branches)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckDeploymentMap = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckDeploymentMap = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestDeployedChangelists(t *testing.T) {
	p := manualPatch()
	for _, tc := range []struct {
		project, branch string
		want            []string
	}{
		{"go", "public", []string{clBase + "go/+/1"}},
		{"go", "internal-release-branch.go1.25.1", []string{clBase + "go/+/2"}},
		{"net", "public", []string{clBase + "net/+/3"}},
		{"net", "internal-release-branch.go1.25.1", nil},
	} {
		got := DeployedChangelists(p, tc.project, tc.branch)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("DeployedChangelists(%s, %s) = %v, want %v", tc.project, tc.branch, got, tc.want)
		}
	}
	p.DeploymentMap = nil
	if got := DeployedChangelists(p, "net", "anything"); len(got) != len(p.Changelists) {
		t.Errorf("non-manual DeployedChangelists = %v, want all changelists", got)
	}
}

func TestDeployedSymbols(t *testing.T) {
	p := manualPatch()
	for _, tc := range []struct {
		xrepo bool
		want  []string
	}{
		{false, []string{"net/http.Transport.RoundTrip"}},
		{true, []string{"golang.org/x/mod/modfile.Parse"}},
	} {
		got := DeployedSymbols(p, tc.xrepo)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("DeployedSymbols(xrepo=%v) = %v, want %v", tc.xrepo, got, tc.want)
		}
	}
	p.DeploymentMap = nil
	for _, xrepo := range []bool{false, true} {
		if got := DeployedSymbols(p, xrepo); len(got) != len(p.Symbols) {
			t.Errorf("non-manual DeployedSymbols(xrepo=%v) = %v, want all symbols", xrepo, got)
		}
	}
}

func TestSubmitTopicPreflight(t *testing.T) {
	for _, test := range []struct {
		name    string
		members int
		closure []int
		hidden  int
		wantErr string
	}{
		{"pair", 2, []int{1, 2}, 0, ""},
		{"singleton_empty", 1, nil, 0, ""},
		{"missing", 2, []int{1}, 0, "omitted"},
		{"empty_pair", 2, nil, 0, "omitted"},
		{"duplicate", 2, []int{1, 1, 2}, 0, "unexpected"},
		{"extra", 2, []int{1, 2, 3}, 0, "unexpected"},
		{"hidden", 2, []int{1, 2}, 1, "non-visible"},
		{"hidden_singleton", 1, nil, 1, "non-visible"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			merged := false
			var submits atomic.Int32
			change := func(n int) *gerrit.ChangeInfo {
				status := "NEW"
				if merged {
					status = gerrit.ChangeStatusMerged
				}
				return &gerrit.ChangeInfo{ID: fmt.Sprint(n), ChangeNumber: n, CurrentRevision: fmt.Sprintf("owner-%d", n), Project: "go", Branch: "security", Topic: "workflow-topic", Status: status, Submittable: !merged, WorkInProgress: test.wantErr != ""}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var response any
				switch r.Method + " " + r.URL.Path {
				case "GET /changes/1", "GET /changes/2":
					var n int
					fmt.Sscanf(r.URL.Path, "/changes/%d", &n)
					response = change(n)
				case "GET /changes/1/submitted_together":
					if got := r.URL.RawQuery; got != "o=NON_VISIBLE_CHANGES" {
						t.Errorf("submitted_together query = %q", got)
					}
					info := gerrit.SubmittedTogetherInfo{NonVisibleChanges: test.hidden}
					for _, n := range test.closure {
						info.Changes = append(info.Changes, change(n))
					}
					response = info
				case "POST /changes/1/submit":
					submits.Add(1)
					merged = true
					response = change(1)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintln(w, ")]}'")
				json.NewEncoder(w).Encode(response)
			}))
			defer server.Close()
			var changes []*gerrit.ChangeInfo
			for n := 1; n <= test.members; n++ {
				changes = append(changes, change(n))
				changes[len(changes)-1].CurrentRevision = fmt.Sprintf("prepared-%d", n)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			taskCtx := &wf.TaskContext{Context: ctx, Logger: &workflowtest.Logger{T: t}}
			err := SubmitChanges(taskCtx, &RealGerritClient{Client: gerrit.NewClient(server.URL, gerrit.NoAuth)}, [][]*gerrit.ChangeInfo{changes}, true)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("SubmitChanges error = %v, want %q", err, test.wantErr)
				}
				if got := submits.Load(); got != 0 {
					t.Errorf("submitted unsafe group %d times", got)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got := submits.Load(); got != 1 {
					t.Errorf("submit calls = %d, want 1", got)
				}
				for _, ci := range changes {
					if ci.Status != gerrit.ChangeStatusMerged {
						t.Errorf("CL %s status = %q, want MERGED", ci.ID, ci.Status)
					}
				}
			}
		})
	}
}

type quarantineGerrit struct {
	GerritClient
	t         *testing.T
	failTopic bool
	validated bool
	ready     []string
}

func (g *quarantineGerrit) MoveChange(ctx context.Context, id, branch string) (gerrit.ChangeInfo, error) {
	for _, member := range []string{"1", "2"} {
		ci, err := g.GerritClient.GetChange(ctx, member)
		if err != nil {
			return gerrit.ChangeInfo{}, err
		}
		if !ci.WorkInProgress {
			g.t.Errorf("moving %s while %s is eligible", id, member)
		}
	}
	return g.GerritClient.MoveChange(ctx, id, branch)
}

func (g *quarantineGerrit) SetTopic(ctx context.Context, id, topic string) error {
	if err := g.GerritClient.SetTopic(ctx, id, topic); err != nil {
		return err
	}
	if g.failTopic {
		g.failTopic = false
		return fmt.Errorf("lost topic acknowledgement")
	}
	return nil
}

func (g *quarantineGerrit) GetSubmittedTogether(ctx context.Context, id string) (gerrit.SubmittedTogetherInfo, error) {
	info, err := g.GerritClient.GetSubmittedTogether(ctx, id)
	if err == nil && len(info.Changes) == 2 {
		g.validated = true
	}
	return info, err
}

func (g *quarantineGerrit) MarkReady(ctx context.Context, id string) error {
	if !g.validated {
		g.t.Errorf("marked %s ready before complete membership was visible", id)
	}
	g.ready = append(g.ready, id)
	return g.GerritClient.MarkReady(ctx, id)
}

func TestSecurityPreparationQuarantineRetry(t *testing.T) {
	repo := NewFakeRepo(t, "go")
	base := repo.Commit(map[string]string{"base": "base"})
	repo.Branch("public", base)
	repo.Branch("checkpoint", base)
	fake := NewFakeGerrit(t, repo)
	ctx := &wf.TaskContext{Context: context.Background(), Logger: &workflowtest.Logger{T: t}}
	plan := SecurityPlan{Chains: []ChangeChain{{}}}
	for n := 1; n <= 2; n++ {
		ci := &gerrit.ChangeInfo{ID: fmt.Sprint(n), ChangeNumber: n, Branch: "public", Submittable: true, WorkInProgress: n == 2}
		fake.AddChange("go", ci.ID, ci, "fix")
		plan.Chains[0].Changes = append(plan.Chains[0].Changes, PlannedChange{Change: ci, WorkInProgress: ci.WorkInProgress, Patch: &relmeta.SecurityPatch{DeploymentMap: map[string]string{"manual": "go:public"}}})
	}
	client := &quarantineGerrit{GerritClient: fake, t: t, failTopic: true}
	if _, err := MoveAndRebaseAll(ctx, client, Checkpoint{Branch: "checkpoint"}, plan); err == nil || !strings.Contains(err.Error(), "acknowledgement") {
		t.Fatalf("first preparation = %v, want lost acknowledgement", err)
	}
	for _, id := range []string{"1", "2"} {
		ci, err := fake.GetChange(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !ci.WorkInProgress {
			t.Errorf("CL %s not quarantined after partial preparation", id)
		}
	}
	if len(client.ready) != 0 {
		t.Errorf("premature ready calls: %v", client.ready)
	}
	if _, err := MoveAndRebaseAll(ctx, client, Checkpoint{Branch: "checkpoint"}, plan); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(client.ready, ","); got != "1" {
		t.Errorf("ready calls = %q, want only originally-ready CL 1", got)
	}
	for _, id := range []string{"1", "2"} {
		ci, err := fake.GetChange(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if ci.WorkInProgress != (id == "2") {
			t.Errorf("CL %s WIP = %v, want %v", id, ci.WorkInProgress, id == "2")
		}
		if ci.Branch != "checkpoint" || ci.Topic != SecurityTopic(ctx, "go", "checkpoint", "1") {
			t.Errorf("CL %s not in expected workflow group: %+v", id, ci)
		}
	}
}

func TestCreateCherryPickInitialTopic(t *testing.T) {
	for _, conflicts := range []bool{false, true} {
		t.Run(fmt.Sprint(conflicts), func(t *testing.T) {
			var creates atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintln(w, ")]}'")
				switch r.Method + " " + r.URL.Path {
				case "POST /changes/1/revisions/current/cherrypick":
					var input gerrit.CherryPickInput
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
						return
					}
					if input.Topic != "workflow-topic" || input.Destination != "security" || input.Base != "parent-revision" || input.Message != "security fix" || !input.KeepReviewers || !input.AllowConflicts {
						t.Errorf("initial cherry-pick payload = %+v", input)
					}
					creates.Add(1)
					json.NewEncoder(w).Encode(gerrit.ChangeInfo{ID: "2", ContainsGitConflicts: conflicts, Topic: input.Topic})
				case "GET /changes/2":
					json.NewEncoder(w).Encode(gerrit.ChangeInfo{ID: "2", CurrentRevision: "new-revision"})
				default:
					t.Errorf("unexpected eligibility or other request %s %s", r.Method, r.URL)
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := &RealGerritClient{Client: gerrit.NewClient(server.URL, gerrit.NoAuth)}
			ci, gotConflicts, err := client.CreateCherryPick(ctx, "1", "security", "security fix", "parent-revision", "workflow-topic")
			if err != nil {
				t.Fatal(err)
			}
			if creates.Load() != 1 || ci.CurrentRevision != "new-revision" || gotConflicts != conflicts {
				t.Errorf("CreateCherryPick = %+v, conflicts %v; creates %d", ci, gotConflicts, creates.Load())
			}
		})
	}
}
