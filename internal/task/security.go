// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package task

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/build/gerrit"
	wf "golang.org/x/build/internal/workflow"
	goversion "golang.org/x/build/maintner/maintnerd/maintapi/version"
	"golang.org/x/build/relmeta"
	"gopkg.in/yaml.v3"
)

type PatchChanges struct {
	Patch   *relmeta.SecurityPatch
	Changes []*gerrit.ChangeInfo
}

func securityRiders(p *relmeta.SecurityPatch) (string, error) {
	if p.CVE == "" {
		return "", fmt.Errorf("security patch %d has no CVE", p.ID)
	}
	if p.GitHubIssueID == 0 {
		return "", fmt.Errorf("security patch %d has no GitHub issue", p.ID)
	}
	return fmt.Sprintf("Fixes %s\nFor golang/go#%d", p.CVE, p.GitHubIssueID), nil
}

func insertRiders(message, riders string) string {
	message = strings.TrimRight(message, "\n")
	if i := strings.LastIndex(message, "\n\n"); i >= 0 && strings.Contains(message[i+2:], "Change-Id:") {
		return message[:i+2] + riders + "\n\n" + message[i+2:] + "\n"
	}
	return message + "\n\n" + riders + "\n"
}

// PlanPrivateChanges prepares a [SecurityPlan] from the snapshotted relationships
// various patch owner(s) might upload.
//
// The common case is a degenerate tree of size N, where N is the number of
// one-to-one [SecurityPatch] and CL.
func PlanPrivateChanges(ctx *wf.TaskContext, client GerritClient, patches []*PatchChanges) (SecurityPlan, error) {
	nodes, byRevision, err := fetchPrivateChanges(ctx, client, patches)
	if err != nil {
		return SecurityPlan{}, err
	}
	roots, child, err := linkPrivateChanges(ctx, client, nodes, byRevision)
	if err != nil {
		return SecurityPlan{}, err
	}
	var plan SecurityPlan
	visited := map[*PlannedChange]bool{}
	for _, root := range roots {
		var chain ChangeChain
		for node := root; node != nil && !visited[node]; node = child[node] {
			visited[node] = true
			chain.Changes = append(chain.Changes, *node)
		}
		plan.Chains = append(plan.Chains, chain)
	}
	if len(visited) != len(nodes) {
		return SecurityPlan{}, fmt.Errorf("security changes contain a cycle; resolve manually")
	}
	return plan, nil
}

type SecurityPlan struct {
	Chains []ChangeChain
}

type ChangeChain struct {
	Changes []PlannedChange
}

type PlannedChange struct {
	WorkInProgress bool
	Patch          *relmeta.SecurityPatch
	Change         *gerrit.ChangeInfo
}

func fetchPrivateChanges(ctx *wf.TaskContext, client GerritClient, patches []*PatchChanges) ([]*PlannedChange, map[string]*PlannedChange, error) {
	var nodes []*PlannedChange
	byRevision := map[string]*PlannedChange{}
	owned := map[int]bool{}
	for _, p := range patches {
		if !p.Patch.ManuallyDeployed() {
			if _, err := securityRiders(p.Patch); err != nil {
				return nil, nil, err
			}
		}
		for _, change := range p.Changes {
			ci, err := client.GetChange(ctx, change.ID, gerrit.QueryChangesOpt{Fields: []string{"ALL_REVISIONS", "CURRENT_COMMIT"}})
			if err != nil {
				return nil, nil, err
			}
			if owned[ci.ChangeNumber] || ci.Status == gerrit.ChangeStatusAbandoned {
				return nil, nil, fmt.Errorf("duplicate ownership or abandoned CL %s; resolve manually", ci.ID)
			}
			owned[ci.ChangeNumber] = true
			r := ci.Revisions[ci.CurrentRevision]
			if r.Commit == nil || len(r.Commit.Parents) != 1 {
				return nil, nil, fmt.Errorf("CL %s has missing or nonlinear ancestry; resolve manually", ci.ID)
			}
			node := &PlannedChange{Patch: p.Patch, Change: ci, WorkInProgress: ci.WorkInProgress}
			nodes = append(nodes, node)
			for sha := range ci.Revisions {
				if byRevision[sha] != nil {
					return nil, nil, fmt.Errorf("revision %s belongs to multiple CLs; resolve manually", sha)
				}
				byRevision[sha] = node
			}
		}
	}
	return nodes, byRevision, nil
}

func linkPrivateChanges(ctx *wf.TaskContext, client GerritClient, nodes []*PlannedChange, byRevision map[string]*PlannedChange) ([]*PlannedChange, map[*PlannedChange]*PlannedChange, error) {
	child := map[*PlannedChange]*PlannedChange{}
	var roots []*PlannedChange
	for _, node := range nodes {
		ci := node.Change
		var baseline []string
		if ci.Status == gerrit.ChangeStatusMerged {
			baseline = append(baseline, ci.CurrentRevision)
		}
		parent := ci.Revisions[ci.CurrentRevision].Commit.Parents[0].CommitID
		if p := byRevision[parent]; p != nil {
			if child[p] != nil || p.Change.Project != ci.Project || p.Change.Branch != ci.Branch || (p.Change.Status != gerrit.ChangeStatusMerged && ci.Status == gerrit.ChangeStatusMerged) {
				return nil, nil, fmt.Errorf("CL %s has a fork or incompatible prerequisite; resolve manually", ci.ID)
			}
			child[p] = node
		} else {
			roots = append(roots, node)
			baseline = append(baseline, parent)
		}
		if len(baseline) != 0 {
			refs, err := client.GetCommitsInRefs(ctx, ci.Project, baseline, []string{"refs/heads/public"})
			if err != nil {
				return nil, nil, err
			}
			for _, commit := range baseline {
				if !slices.Contains(refs[commit], "refs/heads/public") {
					return nil, nil, fmt.Errorf("CL %s revision or prerequisite %s is outside public; include missing prerequisites or resolve manually", ci.ID, commit)
				}
			}
		}
	}
	return roots, child, nil
}

// MoveAndRebase moves and rebases an unmerged change onto branch.
func MoveAndRebase(ctx *wf.TaskContext, client GerritClient, changeID, branch string) (*gerrit.ChangeInfo, error) {
	ci, err := client.GetChange(ctx, changeID)
	if err != nil || ci.Status == gerrit.ChangeStatusMerged {
		return ci, err
	}
	if ci.Branch != branch {
		moved, err := client.MoveChange(ctx, ci.ID, branch)
		if err != nil {
			return nil, err
		}
		ci = &moved
	}
	rebased, err := client.RebaseChange(ctx, ci.ID, "")
	if err != nil {
		var httpErr *gerrit.HTTPError
		if errors.As(err, &httpErr) && httpErr.Res.StatusCode == http.StatusConflict && string(httpErr.Body) == "Change is already up to date.\n" {
			return ci, nil
		}
		return nil, err
	}
	return &rebased, nil
}

// MoveAndRebaseAll prepares the chains in plan on the checkpoint branch.
func MoveAndRebaseAll(ctx *wf.TaskContext, client GerritClient, cp Checkpoint, plan SecurityPlan) ([][]*gerrit.ChangeInfo, error) {
	var chains [][]*gerrit.ChangeInfo
	for _, chain := range plan.Chains {
		if len(chain.Changes) == 0 {
			continue
		}
		first := chain.Changes[0].Change
		var changes []*gerrit.ChangeInfo
		for _, change := range chain.Changes {
			ci, err := client.GetChange(ctx, strconv.Itoa(change.Change.ChangeNumber))
			if err != nil {
				return nil, err
			}
			if ci.Status != gerrit.ChangeStatusMerged && !ci.WorkInProgress {
				if err := client.MarkWorkInProgress(ctx, ci.ID); err != nil {
					// A retry may race with a human or a previous attempt that
					// already quarantined the CL. That is the desired state.
					if !errors.Is(err, gerrit.ErrNotModified) {
						return nil, err
					}
				}
				ci.WorkInProgress = true
			}
			changes = append(changes, ci)
		}
		topic := SecurityTopic(ctx, first.Project, cp.Branch, strconv.Itoa(first.ChangeNumber))
		tip := ""
		for i, ci := range changes {
			if ci.Status == gerrit.ChangeStatusMerged {
				continue
			}
			if ci.Branch != cp.Branch {
				moved, err := client.MoveChange(ctx, ci.ID, cp.Branch)
				if err != nil {
					return nil, err
				}
				*ci = moved
			}
			tip = ci.ID
			if err := client.SetTopic(ctx, ci.ID, topic); err != nil {
				return nil, err
			}
			ci.Topic = topic
			p := chain.Changes[i].Patch
			if p.ManuallyDeployed() {
				continue
			}
			riders, err := securityRiders(p)
			if err != nil {
				return nil, err
			}
			cm, err := client.GetCommitMessage(ctx, ci.ID)
			if err != nil {
				return nil, err
			}
			if !strings.Contains(cm, riders) {
				if err := client.SetCommitMessage(ctx, ci.ID, insertRiders(cm, riders)); err != nil {
					return nil, err
				}
				ctx.Printf("CL %d: inserted riders", ci.ChangeNumber)
			}
		}
		if tip != "" {
			if _, err := client.RebaseChain(ctx, tip); err != nil {
				var httpErr *gerrit.HTTPError
				if !errors.As(err, &httpErr) || httpErr.Res.StatusCode != http.StatusConflict {
					return nil, err
				}
				switch string(httpErr.Body) {
				case "Change is already up to date.\n", "The whole chain is already up to date.\n":
				default:
					return nil, err
				}
			}
		}
		if err := CheckSubmittedTogether(ctx, client, changes); err != nil {
			return nil, err
		}
		for _, change := range chain.Changes {
			if change.WorkInProgress {
				continue
			}
			ci, err := client.GetChange(ctx, strconv.Itoa(change.Change.ChangeNumber), gerrit.QueryChangesOpt{Fields: []string{"CURRENT_REVISION"}})
			if err != nil {
				return nil, err
			}
			conflicts := ci.Revisions[ci.CurrentRevision].Conflicts
			if ci.Status != gerrit.ChangeStatusMerged && ci.WorkInProgress && (conflicts == nil || !conflicts.ContainsConflicts) {
				if err := client.MarkReady(ctx, ci.ID); err != nil {
					return nil, err
				}
			}
		}
		if len(changes) != 0 {
			chains = append(chains, changes)
		}
	}
	return chains, nil
}

var (
	commitCVERE   = regexp.MustCompile(`(?m)^Fixes CVE-\d{4}-\d+`)
	commitIssueRE = regexp.MustCompile(`(?m)^\w+ (?:golang/go)?#(\d+)`)
	RiderIssueRE  = regexp.MustCompile(`(?m)^\w+ golang/go#(\d+)`)
)

func PrivateChangeURL[T int | string](project string, clNum T) string {
	return fmt.Sprintf("https://go-internal-review.git.corp.google.com/c/%s/+/%v", project, clNum)
}

func DeployedChangelists(p *relmeta.SecurityPatch, project, branch string) []string {
	if !p.ManuallyDeployed() {
		return p.Changelists
	}
	var cls []string
	for _, clURL := range p.Changelists {
		if p.DeploymentMap[clURL] == project+":"+branch {
			cls = append(cls, clURL)
		}
	}
	return cls
}

func DeployedSymbols(p *relmeta.SecurityPatch, xrepo bool) []string {
	if !p.ManuallyDeployed() {
		return p.Symbols
	}
	var syms []string
	for _, sym := range p.Symbols {
		if strings.HasPrefix(sym, "golang.org/x/") == xrepo {
			syms = append(syms, sym)
		}
	}
	return syms
}

func CheckDeploymentMap(p *relmeta.SecurityPatch, project string, branches []string) error {
	if !p.ManuallyDeployed() {
		return nil
	}
	for _, clURL := range p.Changelists {
		deployment, ok := p.DeploymentMap[clURL]
		if !ok {
			return fmt.Errorf("security patch %d: changelist %s is missing from the deployment map", p.ID, clURL)
		}
		deployedProject, branch, ok := strings.Cut(deployment, ":")
		if !ok {
			return fmt.Errorf("security patch %d: changelist %s is deployed to %q, want <project>:<branch>", p.ID, clURL, deployment)
		}
		if deployedProject == project && !slices.Contains(branches, branch) {
			return fmt.Errorf("security patch %d: changelist %s is deployed to %q, want one of %q", p.ID, clURL, branch, branches)
		}
	}
	return nil
}

func CheckPrivateChanges(ctx *wf.TaskContext, client GerritClient, project string, patches []*relmeta.SecurityPatch, backports BackportManifest) ([]*PatchChanges, error) {
	var (
		checked  []*PatchChanges
		lintErrs []error
	)
	for _, p := range patches {
		if p.Track == relmeta.Public {
			continue
		}
		var cls []*gerrit.ChangeInfo
		for _, clURL := range DeployedChangelists(p, project, "public") {
			_, num, ok := strings.Cut(clURL, "/+/")
			if !ok {
				return nil, fmt.Errorf("security patch %d: malformed changelist URL %q", p.ID, clURL)
			}
			ci, err := client.GetChange(ctx, num, gerrit.QueryChangesOpt{Fields: []string{"SUBMITTABLE"}})
			if err != nil {
				return nil, err
			}
			if ci.Project != project {
				return nil, fmt.Errorf("change %s is for project %q, want %q", PrivateChangeURL(project, num), ci.Project, project)
			}
			if ci.Status == gerrit.ChangeStatusMerged {
				cls = append(cls, ci)
				continue
			}
			if !ci.Submittable {
				return nil, fmt.Errorf("change %s is not submittable", PrivateChangeURL(project, num))
			}
			ra, err := client.GetRevisionActions(ctx, num, "current")
			if err != nil {
				return nil, err
			}
			if ra["submit"] == nil || !ra["submit"].Enabled {
				return nil, fmt.Errorf("change %s is not submittable", PrivateChangeURL(project, num))
			}
			if ci.Branch == "public" {
				cm, err := client.GetCommitMessage(ctx, num)
				if err != nil {
					return nil, err
				}
				if p.ManuallyDeployed() {
					if err := checkManualRiders(p, "public", cm, backports); err != nil {
						lintErrs = append(lintErrs, fmt.Errorf("change %s: %w", PrivateChangeURL(project, num), err))
					}
				} else {
					if commitCVERE.MatchString(cm) {
						lintErrs = append(lintErrs, fmt.Errorf("change %s must not contain a CVE reference", PrivateChangeURL(project, num)))
					}
					if commitIssueRE.MatchString(cm) {
						lintErrs = append(lintErrs, fmt.Errorf("change %s must not contain a GitHub issue reference", PrivateChangeURL(project, num)))
					}
				}
			}
			cls = append(cls, ci)
		}
		for _, clURL := range p.Changelists {
			deployedProject, branch, _ := strings.Cut(p.DeploymentMap[clURL], ":")
			if deployedProject != project || branch == "public" {
				continue
			}
			_, num, ok := strings.Cut(clURL, "/+/")
			if !ok {
				return nil, fmt.Errorf("security patch %d: malformed changelist URL %q", p.ID, clURL)
			}
			cm, err := client.GetCommitMessage(ctx, num)
			if err != nil {
				return nil, err
			}
			if err := checkManualRiders(p, branch, cm, backports); err != nil {
				lintErrs = append(lintErrs, fmt.Errorf("change %s: %w", PrivateChangeURL(project, num), err))
			}
		}
		checked = append(checked, &PatchChanges{Patch: p, Changes: cls})
	}
	if err := errors.Join(lintErrs...); err != nil {
		return nil, err
	}
	return checked, nil
}

func checkManualRiders(p *relmeta.SecurityPatch, branch, message string, backports BackportManifest) error {
	if p.CVE == "" {
		return fmt.Errorf("security patch %d has no CVE", p.ID)
	}
	if p.GitHubIssueID == 0 {
		return fmt.Errorf("security patch %d has no GitHub issue", p.ID)
	}
	lines := strings.Split(message, "\n")
	hasIssue := func(verb string, number int64) bool {
		return slices.Contains(lines, fmt.Sprintf("%s golang/go#%d", verb, number)) || slices.Contains(lines, fmt.Sprintf("%s #%d", verb, number))
	}
	var errs []error
	if rider := "Fixes " + p.CVE; !slices.Contains(lines, rider) {
		errs = append(errs, fmt.Errorf("missing rider %q", rider))
	}
	// TODO(nealpatel): Tighten this to just `For` for parity.
	if !hasIssue("For", p.GitHubIssueID) && !hasIssue("Fixes", p.GitHubIssueID) {
		errs = append(errs, fmt.Errorf("missing rider %q", fmt.Sprintf("For golang/go#%d", p.GitHubIssueID)))
	}
	if branch != "public" {
		x, ok := goversion.Go1PointX(strings.TrimPrefix(branch, "internal-release-branch."))
		if !ok {
			return fmt.Errorf("branch %q is not an internal release branch", branch)
		}
		if prefix := fmt.Sprintf("[release-branch.go1.%d] ", x); !strings.HasPrefix(message, prefix) {
			errs = append(errs, fmt.Errorf("missing subject prefix %q", strings.TrimSpace(prefix)))
		}
		line := fmt.Sprintf("1.%d", x)
		backport, ok := backports[p.ID][line]
		if !ok {
			return fmt.Errorf("security patch %d has no backport issue for %s", p.ID, line)
		}
		if !hasIssue("Fixes", backport) {
			errs = append(errs, fmt.Errorf("missing rider %q", fmt.Sprintf("Fixes golang/go#%d", backport)))
		}
	}
	return errors.Join(errs...)
}

// SecurityTopic returns a workflow-scoped topic for a change chain.
func SecurityTopic(ctx *wf.TaskContext, project, branch, chain string) string {
	return fmt.Sprintf("relui-%s-%x", ctx.WorkflowID, sha256.Sum256([]byte(fmt.Sprintf("%q %q %q", project, branch, chain))))
}

// CheckSubmittedTogether verifies the exact submission closure of changes.
func CheckSubmittedTogether(ctx context.Context, client GerritClient, changes []*gerrit.ChangeInfo) error {
	var open []*gerrit.ChangeInfo
	for _, ci := range changes {
		if ci.Status != gerrit.ChangeStatusMerged {
			open = append(open, ci)
		}
	}
	if len(open) == 0 {
		return nil
	}
	first := open[0]
	want := map[int]bool{}
	for _, ci := range open {
		if ci.Topic == "" || ci.Topic != first.Topic || ci.Project != first.Project || ci.Branch != first.Branch || ci.ChangeNumber <= 0 || want[ci.ChangeNumber] || ci.Status == gerrit.ChangeStatusAbandoned {
			return fmt.Errorf("invalid security submission group containing %s", ci.ID)
		}
		want[ci.ChangeNumber] = true
	}
	info, err := client.GetSubmittedTogether(ctx, first.ID)
	if err != nil {
		return err
	}
	if info.NonVisibleChanges != 0 {
		return fmt.Errorf("topic %s includes %d non-visible changes", first.Topic, info.NonVisibleChanges)
	}
	if len(open) == 1 && len(info.Changes) == 0 {
		return nil
	}
	for _, ci := range info.Changes {
		if ci.Project != first.Project || ci.Branch != first.Branch || ci.Topic != first.Topic || !want[ci.ChangeNumber] {
			return fmt.Errorf("unexpected submitted_together member %s for topic %s", ci.ID, first.Topic)
		}
		delete(want, ci.ChangeNumber)
	}
	if len(want) != 0 {
		return fmt.Errorf("submitted_together omitted %d intended members of topic %s", len(want), first.Topic)
	}
	return nil
}

// SubmitChanges waits for and submits complete change chains.
// If markReady is set, work-in-progress changes that have no
// conflicts are first marked ready for review.
func SubmitChanges(ctx *wf.TaskContext, client GerritClient, chains [][]*gerrit.ChangeInfo, markReady bool) error {
	submitted := map[string]bool{}
	_, err := AwaitCondition(ctx, 10*time.Second, func() (string, bool, error) {
		remaining := 0
		for _, changes := range chains {
			var open []*gerrit.ChangeInfo
			allReady := true
			for _, change := range changes {
				ci, err := client.GetChange(ctx, change.ID, gerrit.QueryChangesOpt{Fields: []string{"SUBMITTABLE", "CURRENT_REVISION"}})
				if err != nil {
					return "", false, err
				}
				*change = *ci
				ci = change
				if ci.Status == gerrit.ChangeStatusMerged {
					continue
				}
				remaining++
				open = append(open, ci)
			}
			if len(open) == 0 || submitted[open[0].Topic] {
				continue
			}
			if err := CheckSubmittedTogether(ctx, client, changes); err != nil {
				return "", false, err
			}
			for _, ci := range open {
				conflicts := ci.Revisions[ci.CurrentRevision].Conflicts
				if markReady && ci.WorkInProgress && (conflicts == nil || !conflicts.ContainsConflicts) {
					var httpErr *gerrit.HTTPError
					if err := client.MarkReady(ctx, ci.ID); err != nil {
						if !errors.As(err, &httpErr) || httpErr.Res.StatusCode != http.StatusForbidden {
							return "", false, err
						}
						ctx.Printf("CL %s must be marked ready by its patch owner", ci.ID)
					} else {
						ci.WorkInProgress = false
					}
				}
				allReady = allReady && ci.Submittable && !ci.WorkInProgress && ci.Status != gerrit.ChangeStatusAbandoned
			}
			if !allReady {
				continue
			}
			ctx.DisableRetries()
			// Gerrit confusingly submits a topic in CL-number order,
			// not dependency order, so a stack whose numbers do not
			// ascend either fails to submit or lands out of order.
			// TODO(crbug.com/40003843): Drop this workaround after the issue is fixed in Gerrit.
			if !slices.IsSortedFunc(open, func(a, b *gerrit.ChangeInfo) int { return a.ChangeNumber - b.ChangeNumber }) {
				var stack []string
				for _, ci := range open {
					stack = append(stack, strconv.Itoa(ci.ChangeNumber))
				}
				return "", false, fmt.Errorf("topic %s is ready but cannot be submitted: Gerrit submits a topic in CL-number order, and this stack's order is %s; remove the topic from each CL, submit them one at a time in that order, then retry", open[0].Topic, strings.Join(stack, ", "))
			}
			if _, err := client.SubmitChange(ctx, open[0].ID); err != nil {
				return "", false, err
			}
			submitted[open[0].Topic] = true
			for _, ci := range open {
				current, err := client.GetChange(ctx, ci.ID)
				if err != nil {
					return "", false, err
				}
				*ci = *current
				if current.Status == gerrit.ChangeStatusMerged {
					remaining--
				}
			}
			ctx.Printf("Submitted topic %s; awaiting all %d members MERGED", open[0].Topic, len(open))
		}
		return "", remaining == 0, nil
	})
	return err
}

func AwaitSubmitted(ctx *wf.TaskContext, client GerritClient, changeIDs []string) error {
	if len(changeIDs) == 0 {
		ctx.Printf("No CLs were necessary.")
		return nil
	}
	ctx.Printf("Awaiting review/submit of %d changes.", len(changeIDs))
	for _, c := range changeIDs {
		ctx.Printf("• %s", ChangeLink(c))
	}
	_, err := AwaitCondition(ctx, 10*time.Second, func() (struct{}, bool, error) {
		for _, c := range changeIDs {
			_, submitted, err := client.Submitted(ctx, c, "")
			if err != nil {
				return struct{}{}, false, err
			}
			if !submitted {
				return struct{}{}, false, nil
			}
		}
		return struct{}{}, true, nil
	})
	return err
}

type Checkpoint struct {
	Branch       string
	StartingHead string
}

func CreateCheckpoint(ctx *wf.TaskContext, client GerritClient, project, prefix string) (Checkpoint, error) {
	publicHead, err := client.ReadBranchHead(ctx, project, "public")
	if err != nil {
		return Checkpoint{}, err
	}
	// Append the formatted timestamp to make any restarts idempotent.
	branch := prefix + "-" + time.Now().UTC().Format("20060102-150405")
	if _, err := client.CreateBranch(ctx, project, branch, gerrit.BranchInput{Revision: publicHead}); err != nil {
		return Checkpoint{}, err
	}
	return Checkpoint{Branch: branch, StartingHead: publicHead}, nil
}

func ConvertPatchChangelists(ctx *wf.TaskContext, private, public GerritClient, project string, rm *relmeta.ReleaseMilestone, patches []*PatchChanges, reviewers []string) (*relmeta.ReleaseMilestone, error) {
	if rm == nil || len(patches) == 0 {
		return rm, nil
	}
	var sps []*relmeta.SecurityPatch
	for _, p := range patches {
		sps = append(sps, p.Patch)
	}
	external, err := ResolveExternalChangelists(ctx, private, public, project, sps)
	if err != nil {
		return nil, err
	}
	return ConvertInternalChangelists(ctx, private, strconv.FormatInt(rm.ID, 10), external, reviewers)
}

func ReadCheckpointHead(ctx context.Context, client GerritClient, project string, cp Checkpoint) (string, error) {
	return client.ReadBranchHead(ctx, project, cp.Branch)
}

// ProposeTargetReleases mails one CL for the std/cmd patches without target releases.
func ProposeTargetReleases(ctx *wf.TaskContext, private GerritClient, milestoneNum string, nextMinors, reviewers []string) (string, error) {
	if private == nil || milestoneNum == "" {
		return "", nil
	}
	const project = "security-metadata"
	head, err := private.ReadBranchHead(ctx, project, "main")
	if err != nil {
		return "", err
	}
	fp := path.Join("data", "milestones", milestoneNum+".yaml")
	data, err := private.ReadFile(ctx, project, head, fp)
	if err != nil {
		return "", err
	}
	var rm relmeta.ReleaseMilestone
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // Don't drop unrecognized fields when rewriting the milestone.
	if err := dec.Decode(&rm); err != nil {
		return "", fmt.Errorf("decoding %s: %w", fp, err)
	}
	changed := false
	for _, p := range rm.Patches {
		if p == nil {
			return "", fmt.Errorf("%s: null security patch", fp)
		}
		mod := VulnModule(p.Package)
		if (mod == "std" || mod == "cmd") && len(p.TargetReleases) == 0 {
			p.TargetReleases = nextMinors
			changed = true
		}
	}
	if !changed {
		return "", nil
	}
	updated, err := yaml.Marshal(&rm)
	if err != nil {
		return "", err
	}
	subject := "data/milestones: add target releases for http://b/" + milestoneNum
	query := fmt.Sprintf("project:%s branch:main status:open subject:%q", project, subject)
	open, err := private.QueryChanges(ctx, query)
	if err != nil {
		return "", err
	}

	// A previous run may have created the CL without finishing the edit.
	// Leave it to the coordinator to inspect it before retrying.
	ctx.DisableRetries()
	for _, cl := range open {
		if cl.Subject == subject {
			return "", fmt.Errorf("target release proposal already open: submit or abandon %s before retrying", PrivateChangeURL(project, cl.ChangeNumber))
		}
	}
	return private.CreateAutoSubmitChange(ctx, gerrit.ChangeInput{
		Project: project,
		Branch:  "main",
		Subject: subject,
	}, reviewers, map[string]string{fp: string(updated)})
}

// AwaitSecurityMetadataChange waits for a proposed metadata edit, if any, to land.
func AwaitSecurityMetadataChange(ctx *wf.TaskContext, private GerritClient, changeID string) error {
	if changeID == "" {
		ctx.Printf("No CL was necessary.")
		return nil
	}
	const project = "security-metadata"
	link := changeID
	if num, ok := strings.CutPrefix(changeID, project+"~"); ok && numOnlyRE.MatchString(num) {
		link = PrivateChangeURL(project, num)
	}
	ctx.Printf("Awaiting review/submit of %s", link)
	_, err := AwaitCondition(ctx, 10*time.Second, func() (string, bool, error) {
		return private.Submitted(ctx, changeID, "")
	})
	return err
}
