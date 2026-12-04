package agentcore

import (
	"errors"
	"sync"
)

var (
	defaultStreamFnMu sync.RWMutex
	defaultStreamFn   StreamFn
)

// port: stream-fn.ts setDefaultStreamFn
// Configure the fallback used by Agent and low-level loops when callers omit streamFn.
//
// Hosts that provide a default model runtime can install its stream function here
// without making agentcore depend on a provider catalog or compatibility layer.
func SetDefaultStreamFn(streamFn StreamFn) {
	defaultStreamFnMu.Lock()
	defer defaultStreamFnMu.Unlock()
	defaultStreamFn = streamFn
}

// port: stream-fn.ts getDefaultStreamFn
func getDefaultStreamFn() (StreamFn, error) {
	defaultStreamFnMu.RLock()
	defer defaultStreamFnMu.RUnlock()
	if defaultStreamFn == nil {
		return nil, errors.New("No default stream function configured. Pass streamFn explicitly or call setDefaultStreamFn().")
	}
	return defaultStreamFn, nil
}
