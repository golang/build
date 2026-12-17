// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package task

import (
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/build/gerrit"
	wf "golang.org/x/build/internal/workflow"
	"golang.org/x/build/relmeta"
)

type PublicizeParams struct {
	Git            *Git
	Public         GerritClient
	Project        string
	TargetBranch   string
	StartingHead   string
	Private        GerritClient
	PrivateProject string
	PrivateBranch  string // a git branch that's expected to contain SecurityCommit
	SecurityCommit string
	Labels         []string
	Reviewers      []string

	// AllowPublicBranchAdvance replays the fixes on a descendant of StartingHead.
	// If they conflict, mail the whole stack on StartingHead as WIP without labels.
	AllowPublicBranchAdvance bool
}

// PublicizePrivateChanges fetches in.SecurityCommit and then upstreams it to the public origin
// at in.Public.GitRepoURL(in.Project) onto a branch named in.TargetBranch. At a high-level,
// it's doing the equivalent of:
//
//	git push {publicOrigin} {securityCommit}:refs/for/{targetBranch}
func PublicizePrivateChanges(ctx *wf.TaskContext, in PublicizeParams) (changeIDs []string, _ error) {
	/*
		In practice we need to setup a temporary git repository that has securityCommit
		available. It turns out not to be hard to use cherry-pick on a commit range to rewrite
		the committer to be that of relui, so do that (it might be more clear and accurate,
		and it also means no need to grant forgeCommitter permission to relui).
		So the low-level git commands we run look like this:

			git clone -b release-branch.go1.N https://go.googlesource.com/go
			git fetch https://go-internal.googlesource.com/go internal-release-branch.go1.N.M
			git cherry-pick {startingHead}..{securityCommit}
			git push {publicOrigin} HEAD:refs/for/{targetBranch}%l=Auto-Submit+1,l=TryBot-Bypass+1,r=reviewer@golang.org

		Finally we resolve the newly created CLs by Change-Id and return those to be awaited for.
	*/
	topic := SecurityTopic(ctx, in.Project, in.TargetBranch, "public")
	if head, err := in.Public.ReadBranchHead(ctx, in.Project, in.TargetBranch); err != nil {
		return nil, fmt.Errorf("reading public branch head (safe to retry this step): %w", err)
	} else if head != in.StartingHead && !in.AllowPublicBranchAdvance {
		return nil, fmt.Errorf("head of public %q branch is %q, want %q; retrying this step alone will not help; restart the release workflow to re-coalesce against the current head", in.TargetBranch, head, in.StartingHead)
	}
	if head, err := in.Private.ReadBranchHead(ctx, in.PrivateProject, in.PrivateBranch); err != nil {
		return nil, fmt.Errorf("reading private branch head (safe to retry this step): %w", err)
	} else if head != in.SecurityCommit {
		return nil, fmt.Errorf("head of private %q branch is %q, want %q; retrying this step alone will not help; restart the release workflow to re-coalesce against the current head", in.PrivateBranch, head, in.SecurityCommit)
	}
	publicOrigin := in.Public.GitRepoURL(in.Project)
	repo, err := in.Git.CloneBranch(ctx, publicOrigin, in.TargetBranch)
	if err != nil {
		return nil, fmt.Errorf("cloning public repo (safe to retry this step): %w", err)
	}
	defer repo.Close()
	ctx.Printf("cloned public repo")

	privateOrigin, privateRef := in.Private.GitRepoURL(in.PrivateProject), "refs/heads/"+in.PrivateBranch
	ctx.Printf("fetching %s from %s", privateRef, privateOrigin)
	if _, err := repo.RunCommand(ctx, "fetch", privateOrigin, privateRef); err != nil {
		return nil, fmt.Errorf("fetching private branch (safe to retry this step): %w", err)
	}
	ctx.Printf("fetched")

	existingCLs, err := checkAlreadyPublicized(ctx, repo, in.Public, in.Project, in.TargetBranch, in.StartingHead, in.SecurityCommit)
	if err != nil {
		return nil, err
	}
	if len(existingCLs) != 0 {
		ctx.Printf("All %d security CLs already exist on public Gerrit; skipping push.", len(existingCLs))
		for _, c := range existingCLs {
			ctx.Printf("• %s", ChangeLink(c))
		}
		if err := checkPublicizedTopic(ctx, in.Public, existingCLs, topic); err != nil {
			return nil, err
		}
		return existingCLs, nil
	}

	wip, err := prepareDisclosureStack(ctx, repo, in)
	if err != nil {
		return nil, err
	}
	options := []string{"topic=" + topic}
	if wip {
		options = append(options, "wip")
	} else {
		for _, l := range in.Labels {
			options = append(options, "l="+l)
		}
	}
	reviewerEmails, err := coordinatorEmails(in.Reviewers)
	if err != nil {
		return nil, fmt.Errorf("resolving coordinator emails (safe to retry this step): %w", err)
	}
	for _, r := range reviewerEmails {
		options = append(options, "r="+r)
	}
	refspec := fmt.Sprintf("HEAD:refs/for/%s%%%s", in.TargetBranch, strings.Join(options, ","))

	// What's coming up next involves side-effects in external systems,
	// so beyond this point of the task we want manual retries only, not automated ones.
	ctx.DisableRetries()

	ctx.Printf("pushing %s to %s", refspec, publicOrigin)
	if _, err := repo.RunCommand(ctx, "push", publicOrigin, refspec); err != nil {
		return nil, fmt.Errorf("pushing security CLs to public Gerrit (manual intervention required): %w", err)
	}
	changeIDs, err = checkAlreadyPublicized(ctx, repo, in.Public, in.Project, in.TargetBranch, in.StartingHead, in.SecurityCommit)
	if err != nil || len(changeIDs) == 0 {
		return nil, fmt.Errorf("push succeeded but public CL lookup is incomplete (%v); inspect Gerrit before manually retrying; do not blindly repush", err)
	}

	if err := checkPublicizedTopic(ctx, in.Public, changeIDs, topic); err != nil {
		return nil, err
	}
	ctx.Printf("Mailed %d changes to await for:", len(changeIDs))
	for _, c := range changeIDs {
		ctx.Printf("• %s", ChangeLink(c))
	}

	return changeIDs, nil
}

// prepareDisclosureStack decides the state of the whole topic before its single push.
func prepareDisclosureStack(ctx *wf.TaskContext, repo *GitDir, in PublicizeParams) (wip bool, _ error) {
	if in.AllowPublicBranchAdvance {
		// In particular, don't push from the checkpoint base if it is no longer
		// in public history: that could publish more than the intended fixes.
		for _, tip := range []string{"HEAD", in.SecurityCommit} {
			if _, err := repo.RunCommand(ctx, "merge-base", "--is-ancestor", in.StartingHead, tip); err != nil {
				return false, fmt.Errorf("checkpoint base %s is not an ancestor of %s: %v", in.StartingHead, tip, err)
			}
		}
	}
	pick := func() error {
		_, err := repo.RunCommand(ctx, "cherry-pick", in.StartingHead+".."+in.SecurityCommit)
		return err
	}
	cherryPickError := pick()
	if cherryPickError == nil {
		return false, nil
	}
	if !in.AllowPublicBranchAdvance {
		return false, fmt.Errorf("cherry-picking security fixes (safe to retry this step): %v", cherryPickError)
	}
	// Only a real merge conflict gets the WIP fallback, not an empty
	// cherry-pick, a bad object, or some other Git failure.
	unmerged, err := repo.RunCommand(ctx, "ls-files", "--unmerged")
	if err != nil {
		return false, err
	}
	if len(unmerged) == 0 {
		return false, fmt.Errorf("cherry-picking security fixes: %v", cherryPickError)
	}
	id, err := repo.RunCommand(ctx, "show", "-s", "--format=%(trailers:key=Change-Id,valueonly)", "CHERRY_PICK_HEAD")
	if err != nil {
		return false, err
	}
	ctx.Printf("Conflict replaying %s on %s. Mailing the stack as WIP on its original base; rebase and resolve before marking ready.",
		"https://go-review.googlesource.com/q/"+strings.TrimSpace(string(id)), in.TargetBranch)
	if _, err := repo.RunCommand(ctx, "cherry-pick", "--abort"); err != nil {
		return false, err
	}
	if _, err := repo.RunCommand(ctx, "reset", "--hard", in.StartingHead); err != nil {
		return false, err
	}
	if err := pick(); err != nil {
		return false, fmt.Errorf("replaying security fixes on checkpoint base: %v", err)
	}
	return true, nil
}

func checkPublicizedTopic(ctx *wf.TaskContext, public GerritClient, ids []string, topic string) error {
	var changes []*gerrit.ChangeInfo
	for _, id := range ids {
		ci, err := public.GetChange(ctx, id)
		if err != nil {
			return err
		}
		if ci.Topic != topic {
			return fmt.Errorf("public CL %s has topic %q, want %q; inspect Gerrit before retrying", id, ci.Topic, topic)
		}
		changes = append(changes, ci)
	}
	return CheckSubmittedTogether(ctx, public, changes)
}

var changeIDRe = regexp.MustCompile(`(?m)^Change-Id: (I[0-9a-f]{40})$`)

// checkAlreadyPublicized returns a complete slice of already disclosed CLs
// or an empty slice, indicating the caller owns pushing. The expected changes
// come from startingHead..securityCommit, independently of the checkout state.
//
// If the number of resolved CLs does not match the complete list, an error
// is returned. checkAlreadyPublicized assumes that any state that is not
// "total disclosure" or "no disclosure" is an error requiring manual review.
func checkAlreadyPublicized(ctx *wf.TaskContext, repo *GitDir, public GerritClient, project, targetBranch, startingHead, securityCommit string) ([]string, error) {
	out, err := repo.RunCommand(ctx, "log", "--format=%H %B%x00", startingHead+".."+securityCommit)
	if err != nil {
		return nil, fmt.Errorf("listing security commits: %w", err)
	}
	var ids []string
	seen := map[string]bool{}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		hash, body, ok := strings.Cut(entry, " ")
		matches := changeIDRe.FindAllStringSubmatch(body, -1)
		if !ok || len(matches) != 1 || strings.Count(body, "Change-Id:") != 1 || seen[matches[0][1]] {
			return nil, fmt.Errorf("commit %s must have exactly one valid, distinct Change-Id (manual intervention required)", hash)
		}
		seen[matches[0][1]] = true
		ids = append(ids, matches[0][1])
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no security commits to disclose (manual intervention required)")
	}
	var existing []string
	for _, id := range ids {
		ci, err := findPublicChange(ctx, public, project, targetBranch, id)
		if err != nil {
			return nil, err
		}
		if ci != nil {
			existing = append(existing, fmt.Sprintf("%s~%d", project, ci.ChangeNumber))
		}
	}
	if len(existing) != 0 && len(existing) != len(ids) {
		return nil, fmt.Errorf("partial publicize detected: %d of %d security CLs exist (manual intervention required)", len(existing), len(ids))
	}
	return existing, nil
}

func findPublicChange(ctx *wf.TaskContext, public GerritClient, project, branch, id string) (*gerrit.ChangeInfo, error) {
	results, err := public.QueryChanges(ctx, fmt.Sprintf("project:%s branch:%s change:%s -is:abandoned", project, branch, id))
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}
	if len(results) != 1 || results[0].ChangeNumber <= 0 || results[0].Project != project || results[0].Branch != branch || results[0].ChangeID != id || results[0].Status == gerrit.ChangeStatusAbandoned {
		return nil, fmt.Errorf("ambiguous or mismatched public CL for %s on %s/%s (manual intervention required)", id, project, branch)
	}
	return results[0], nil
}

func ResolveExternalChangelists(ctx *wf.TaskContext, private, public GerritClient, project string, patches []*relmeta.SecurityPatch) (map[string]string, error) {
	external := make(map[string]string)
	for _, p := range patches {
		if p.Track == relmeta.Public {
			continue
		}
		for _, clURL := range DeployedChangelists(p, project, "public") {
			_, num, ok := strings.Cut(clURL, "/+/")
			if !ok {
				continue
			}
			privateCI, err := private.GetChange(ctx, num)
			if err != nil {
				return nil, err
			}
			id := privateCI.ChangeID
			if len(id) != 41 || !changeIDRe.MatchString("Change-Id: "+id) {
				return nil, fmt.Errorf("private CL %s has invalid Change-Id (manual intervention required)", clURL)
			}
			ci, err := findPublicChange(ctx, public, project, "master", id)
			if err != nil {
				return nil, err
			}
			if ci == nil {
				return nil, fmt.Errorf("no public master CL for %s (Change-Id %s); mail it to master, then retry", clURL, id)
			}
			external[clURL] = fmt.Sprintf("https://go.dev/cl/%d", ci.ChangeNumber)
		}
	}
	return external, nil
}
