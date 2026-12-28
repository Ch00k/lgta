//go:build integration

package github_test

import (
	"testing"

	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/forge/forgetest"
	"github.com/Ch00k/lgta/internal/forge/github"
)

// TestSandboxStatus has three clients set the commit status of a real pull request.
func TestSandboxStatus(t *testing.T) {
	token := sandboxToken(t)
	pull := newSandboxChange(t, token)

	base := pull.branch("base", "", "Start", map[string]string{"main.go": "package main\n"})
	pull.branch("head", base, "Change it", map[string]string{"main.go": "package other\n"})

	number := pull.open().GetNumber()
	clients := make([]forge.Forge, 3)

	for i := range clients {
		client, err := github.New("sandbox", "https://github.com", token)
		if err != nil {
			t.Fatal(err)
		}

		clients[i] = client
	}

	change, err := clients[0].Change(t.Context(), sandbox, number)
	if err != nil {
		t.Fatal(err)
	}

	forgetest.CheckLogin(t, clients[0], change)
	forgetest.CheckStatuses(t, clients, change)
}

// TestSandboxResolve resolves a thread of a real pull request.
func TestSandboxResolve(t *testing.T) {
	token := sandboxToken(t)
	pull := newSandboxChange(t, token)

	base := pull.branch("base", "", "Start", map[string]string{"main.go": "package main\n"})
	pull.branch("head", base, "Change it", map[string]string{"main.go": "package other\n"})

	client, err := github.New("sandbox", "https://github.com", token)
	if err != nil {
		t.Fatal(err)
	}

	change, err := client.Change(t.Context(), sandbox, pull.open().GetNumber())
	if err != nil {
		t.Fatal(err)
	}

	forgetest.CheckResolve(t, client, change, base,
		&forge.Place{Path: "main.go", OldPath: "main.go", First: forge.Line{New: 1}, Last: forge.Line{New: 1}})
}

// TestSandboxPermissions checks that the token of the sandbox can do everything there.
func TestSandboxPermissions(t *testing.T) {
	client, err := github.New("sandbox", "https://github.com", sandboxToken(t))
	if err != nil {
		t.Fatal(err)
	}

	forgetest.CheckPermissions(t, client, sandbox)
}
