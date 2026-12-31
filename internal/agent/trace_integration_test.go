package agent_test

import (
	"testing"

	"ok-gobot/internal/agent"
	"ok-gobot/internal/evolution"
	"ok-gobot/internal/storage"
)

func TestHubToolTraces(t *testing.T) {
	agent.RunHubToolTraces(t, func(store *storage.Store) storage.TaskObserver {
		return evolution.New(evolution.Config{Enabled: true}, store)
	})
}
