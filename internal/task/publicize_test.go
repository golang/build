// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package task

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"golang.org/x/build/gerrit"
	wf "golang.org/x/build/internal/workflow"
	"golang.org/x/build/internal/workflowtest"
)

func TestCheckAlreadyPublicizedIgnoresAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			t.Skip("Requires bash shell scripting support.")
		}

		pubRepo := NewFakeRepo(t, "go")
		base := pubRepo.Commit(map[string]string{"README": "hello"})
		pubRepo.Branch("release-branch.go1.26", base)

		privRepo := CloneFakeRepo(t, "go", pubRepo)
		privRepo.Branch("internal-release-branch.go1.26.1", base)
		privRepo.CommitOnBranchWithMessage("internal-release-branch.go1.26.1",
			"crypto/tls: fix vuln\n\nFixes CVE-2026-1234\n\nChange-Id: I0000000000000000000000000000000000000001",
			map[string]string{"security1.txt": "fix1"})

		pubGerrit := NewFakeGerrit(t, pubRepo)
		privGerrit := NewFakeGerrit(t, privRepo)
		ctx := &wf.TaskContext{Context: context.Background(), Logger: &workflowtest.Logger{T: t, Task: t.Name()}}

		securityCommit, err := privGerrit.ReadBranchHead(ctx, "go", "internal-release-branch.go1.26.1")
		if err != nil {
			t.Fatal(err)
		}
		pubGerrit.AddChange("go", "pub-1", &gerrit.ChangeInfo{
			ID:           "pub-1",
			ChangeID:     "I0000000000000000000000000000000000000001",
			ChangeNumber: 9001,
			Branch:       "release-branch.go1.26",
			Status:       gerrit.ChangeStatusAbandoned,
		}, "crypto/tls: fix vuln")

		repo, err := new(Git).CloneBranch(ctx, pubGerrit.GitRepoURL("go"), "release-branch.go1.26")
		if err != nil {
			t.Fatal(err)
		}
		defer repo.Close()
		if _, err := repo.RunCommand(ctx, "fetch", privGerrit.GitRepoURL("go"), "refs/heads/internal-release-branch.go1.26.1"); err != nil {
			t.Fatal(err)
		}
		// Leave HEAD at the public base and overwrite FETCH_HEAD. Neither should
		// determine the expected security changes.
		if _, err := repo.RunCommand(ctx, "fetch", pubGerrit.GitRepoURL("go"), "refs/heads/release-branch.go1.26"); err != nil {
			t.Fatal(err)
		}

		existing, err := checkAlreadyPublicized(ctx, repo, pubGerrit, "go", "release-branch.go1.26", base, securityCommit)
		if err != nil {
			t.Fatalf("checkAlreadyPublicized: %v", err)
		}
		if len(existing) != 0 {
			t.Errorf("checkAlreadyPublicized treated abandoned CLs as already publicized: %v", existing)
		}

		// Restore the CL and verify lookup uses the explicit security commit.
		pubGerrit.AddChange("go", "pub-1", &gerrit.ChangeInfo{
			ChangeID:     "I0000000000000000000000000000000000000001",
			ChangeNumber: 9001,
			Branch:       "release-branch.go1.26",
			Status:       gerrit.ChangeStatusNew,
		}, "crypto/tls: fix vuln")
		existing, err = checkAlreadyPublicized(ctx, repo, pubGerrit, "go", "release-branch.go1.26", base, securityCommit)
		if err != nil || !slices.Equal(existing, []string{"go~9001"}) {
			t.Fatalf("checkAlreadyPublicized = %v, %v; want [go~9001], nil", existing, err)
		}
	})
}

func TestPublicizePrivateChangesAlreadyPublicized(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Requires bash shell scripting support.")
	}
	synctest.Test(t, func(t *testing.T) {
		pubRepo := NewFakeRepo(t, "go")
		base := pubRepo.Commit(map[string]string{"README": "hello"})
		privRepo := CloneFakeRepo(t, "go", pubRepo)
		const changeID = "I0000000000000000000000000000000000000001"
		privRepo.runGit("commit", "--allow-empty", "-m", "security fix\n\nChange-Id: "+changeID)
		securityCommit := strings.TrimSpace(string(privRepo.runGit("rev-parse", "HEAD")))
		pubGerrit := NewFakeGerrit(t, pubRepo)
		privGerrit := NewFakeGerrit(t, privRepo)
		ctx := &wf.TaskContext{Context: context.Background(), Logger: &workflowtest.Logger{T: t, Task: t.Name()}}
		pubGerrit.AddChange("go", "pub-1", &gerrit.ChangeInfo{
			ID:           "go~9001",
			ChangeID:     changeID,
			ChangeNumber: 9001,
			Branch:       "master",
			Status:       gerrit.ChangeStatusNew,
			Topic:        SecurityTopic(ctx, "go", "master", "public"),
		}, "security fix")
		existing, err := PublicizePrivateChanges(ctx, PublicizeParams{
			Git: new(Git), Public: pubGerrit, Private: privGerrit,
			Project: "go", TargetBranch: "master", StartingHead: base,
			PrivateProject: "go", PrivateBranch: "master", SecurityCommit: securityCommit,
		})
		if err != nil || !slices.Equal(existing, []string{"go~9001"}) {
			t.Fatalf("PublicizePrivateChanges = %v, %v; want [go~9001], nil", existing, err)
		}
	})
}

func TestPrepareDisclosureStackOnMovingBranch(t *testing.T) {
	for _, tc := range []struct {
		name, publicFile, content string
		wantWIP, wantErr          bool
	}{
		{"unrelated", "other", "unrelated change", false, false},
		{"conflict", "second", "public edit", true, false},
		{"already-applied", "second", "private edit", false, true}, // An empty cherry-pick is not a conflict.
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := NewFakeRepo(t, "go")
			base := repo.Commit(map[string]string{"second": "base"})
			repo.Branch("checkpoint", base)
			repo.CommitOnBranchWithMessage("checkpoint", "first fix", map[string]string{"first": "new file"})
			tip := repo.CommitOnBranchWithMessage("checkpoint", "second fix\n\nChange-Id: I0000000000000000000000000000000000000002", map[string]string{"second": "private edit"})
			master := repo.Commit(map[string]string{tc.publicFile: tc.content})
			ctx := &wf.TaskContext{Context: t.Context(), Logger: &workflowtest.Logger{T: t}}
			wip, err := prepareDisclosureStack(ctx, repo.dir, PublicizeParams{TargetBranch: "master", StartingHead: base, SecurityCommit: tip, AllowPublicBranchAdvance: true})
			if (err != nil) != tc.wantErr || wip != tc.wantWIP {
				t.Fatalf("prepareDisclosureStack = (%v, %v), want WIP %v, error %v", wip, err, tc.wantWIP, tc.wantErr)
			}
			if err != nil {
				return
			}
			wantBase := master
			if wip {
				wantBase = base
			}
			if got := strings.TrimSpace(string(repo.runGit("rev-parse", "HEAD~2"))); got != wantBase {
				t.Errorf("stack base = %s, want %s", got, wantBase)
			}
		})
	}
}
