//go:build integration

package gitlab

import (
	"testing"

	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/forge/forgetest"
)

// TestSandboxStatus has three clients set the commit status of a real merge request.
func TestSandboxStatus(t *testing.T) {
	client, _ := sandboxClient(t)
	change, _ := openSandboxChange(t, client)

	forgetest.CheckLogin(t, client, change)

	clients := make([]forge.Forge, 3)
	for i := range clients {
		clients[i], _ = sandboxClient(t)
	}

	forgetest.CheckStatuses(t, clients, change)
}

// TestSandboxResolve resolves threads of a real merge request, one of them without a place in the diff.
func TestSandboxResolve(t *testing.T) {
	client, _ := sandboxClient(t)
	change, mergeBase := openSandboxChange(t, client)

	forgetest.CheckResolve(t, client, change, mergeBase,
		&forge.Place{Path: "a.txt", OldPath: "a.txt", First: forge.Line{New: 4}, Last: forge.Line{New: 4}}, nil)
}

// TestSandboxPermissions checks that the token of the sandbox can do everything there.
func TestSandboxPermissions(t *testing.T) {
	client, _ := sandboxClient(t)

	forgetest.CheckPermissions(t, client, sandbox)
}
