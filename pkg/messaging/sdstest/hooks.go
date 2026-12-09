// Package sdstest is the process-wide state of the SDS functional-test hooks.
// Each status-backend container is its own process.
package sdstest

import (
	"os"
	"sync"
)

const (
	envHooks               = "STATUS_SDS_TEST_HOOKS"
	envDisableAutoHistoric = "STATUS_DISABLE_AUTO_HISTORIC_MESSAGES"
	envDisableHashFetch    = "STATUS_DISABLE_SDS_HASH_FETCH"
)

type MissingDependency struct {
	MessageID      string   `json:"messageId"`
	EnvelopeHashes []string `json:"envelopeHashes"`
}

type State struct {
	HistoricSyncEnqueues int                 `json:"historicSyncEnqueues"`
	MissingDependencies  []MissingDependency `json:"missingDependencies"`
	HashFetchCount       int                 `json:"hashFetchCount"`
	HashFetches          [][]string          `json:"hashFetches"`
}

var (
	mu sync.Mutex

	dropTopics          map[string]struct{}
	historicEnqueues    int
	missingDependencies []MissingDependency
	hashFetches         [][]string
)

func enabled(name string) bool {
	return os.Getenv(name) == "1"
}

func HooksEnabled() bool {
	return enabled(envHooks)
}

func DisableAutoHistoric() bool {
	return enabled(envDisableAutoHistoric)
}

func DisableHashFetch() bool {
	return enabled(envDisableHashFetch)
}

func SetRelayDropContentTopics(topics []string) {
	mu.Lock()
	defer mu.Unlock()
	if len(topics) == 0 {
		dropTopics = nil
		return
	}
	dropTopics = make(map[string]struct{}, len(topics))
	for _, topic := range topics {
		dropTopics[topic] = struct{}{}
	}
}

func DropRelayed(messageType, contentTopic string) bool {
	if messageType != "relay" || contentTopic == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	_, ok := dropTopics[contentTopic]
	return ok
}

func NoteHistoricSyncEnqueue() {
	if !HooksEnabled() {
		return
	}
	mu.Lock()
	historicEnqueues++
	mu.Unlock()
}

func NoteMissingDependencies(deps []MissingDependency) {
	if !HooksEnabled() || len(deps) == 0 {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for _, dep := range deps {
		missingDependencies = append(missingDependencies, MissingDependency{
			MessageID:      dep.MessageID,
			EnvelopeHashes: cloneStrings(dep.EnvelopeHashes),
		})
	}
}

func NoteHashFetch(hashes []string) {
	if !HooksEnabled() || len(hashes) == 0 {
		return
	}
	mu.Lock()
	hashFetches = append(hashFetches, cloneStrings(hashes))
	mu.Unlock()
}

func Snapshot() State {
	mu.Lock()
	defer mu.Unlock()
	state := State{
		HistoricSyncEnqueues: historicEnqueues,
		MissingDependencies:  make([]MissingDependency, len(missingDependencies)),
		HashFetchCount:       len(hashFetches),
		HashFetches:          make([][]string, len(hashFetches)),
	}
	for i, dep := range missingDependencies {
		state.MissingDependencies[i] = MissingDependency{
			MessageID:      dep.MessageID,
			EnvelopeHashes: cloneStrings(dep.EnvelopeHashes),
		}
	}
	for i, hashes := range hashFetches {
		state.HashFetches[i] = cloneStrings(hashes)
	}
	return state
}

func Reset() {
	mu.Lock()
	defer mu.Unlock()
	dropTopics = nil
	historicEnqueues = 0
	missingDependencies = nil
	hashFetches = nil
}

func cloneStrings(values []string) []string {
	return append([]string(nil), values...)
}
