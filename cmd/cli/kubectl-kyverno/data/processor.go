package data

import (
	"sync"
)

var (
	processor *crdProcessor
	procMu    sync.RWMutex
)

// InjectProcessor installs p as the process-wide CRD processor, replacing any previously injected
// one so each CLI test case starts with its own CRD scope set.
func InjectProcessor(p *crdProcessor) {
	procMu.Lock()
	defer procMu.Unlock()
	processor = p
}

func GetProcessor() *crdProcessor {
	procMu.RLock()
	defer procMu.RUnlock()
	if processor == nil {
		return nil
	}
	return processor
}
