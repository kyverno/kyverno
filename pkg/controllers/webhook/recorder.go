package webhook

import (
	"strings"
	"sync"
)

type Recorder struct {
	lock       sync.Mutex
	data       map[string]bool
	pending    map[string]struct{}
	notifyChan chan string
}

type StateRecorder interface {
	Ready(string) (bool, bool)
	Record(string)
	Unrecord(string)
	ResetScope(func(policyType string) bool, ...string)
	Reset()
	NotifyChannel() <-chan string
	DrainPending() []string
}

func NewStateRecorder(notifyChan chan string) StateRecorder {
	return &Recorder{
		data:       make(map[string]bool),
		pending:    make(map[string]struct{}),
		notifyChan: notifyChan,
	}
}

func (s *Recorder) NotifyChannel() <-chan string {
	return s.notifyChan
}

// DrainPending returns and clears any transition keys that overflowed notifyChan.
func (s *Recorder) DrainPending() []string {
	s.lock.Lock()
	defer s.lock.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	keys := make([]string, 0, len(s.pending))
	for k := range s.pending {
		keys = append(keys, k)
	}
	clear(s.pending)
	return keys
}

func (s *Recorder) Ready(key string) (bool, bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	ready, ok := s.data[key]
	return ready, ok
}

func (s *Recorder) Record(key string) {
	s.lock.Lock()
	ready, ok := s.data[key]
	s.data[key] = true
	s.lock.Unlock()

	if s.notifyChan != nil && (!ok || !ready) {
		s.notifyChan <- key
	}
}

// Unrecord removes key from the recorded state so Ready(key) reports (false, false),
// preserving "never recorded" semantics for policies that are not managed by Kyverno's
// admission webhooks. If key was previously recorded as ready, listeners are notified
// without blocking.
func (s *Recorder) Unrecord(key string) {
	if key == "" {
		return
	}
	s.lock.Lock()
	wasReady, ok := s.data[key]
	delete(s.data, key)
	s.lock.Unlock()

	if ok && wasReady {
		s.notifyNonBlocking(key)
	}
}

// ResetScope deletes recorded keys matching isScope that are no longer in activeKeys,
// without disturbing active keys or other scopes, and notifies listeners without
// blocking for each key that transitioned out of ready.
func (s *Recorder) ResetScope(isScope func(policyType string) bool, activeKeys ...string) {
	active := make(map[string]struct{}, len(activeKeys))
	for _, k := range activeKeys {
		if k != "" {
			active[k] = struct{}{}
		}
	}
	var transitioned []string
	s.lock.Lock()
	for k, wasReady := range s.data {
		polType, _, _ := ParseRecorderKey(k)
		if isScope(polType) {
			if _, ok := active[k]; !ok {
				delete(s.data, k)
				if wasReady {
					transitioned = append(transitioned, k)
				}
			}
		}
	}
	s.lock.Unlock()

	for _, k := range transitioned {
		s.notifyNonBlocking(k)
	}
}

func (s *Recorder) notifyNonBlocking(key string) {
	if s.notifyChan == nil || key == "" {
		return
	}
	select {
	case s.notifyChan <- key:
	default:
		s.lock.Lock()
		if s.pending == nil {
			s.pending = make(map[string]struct{})
		}
		s.pending[key] = struct{}{}
		s.lock.Unlock()
		select {
		case s.notifyChan <- "":
		default:
		}
	}
}

func (s *Recorder) Reset() {
	s.lock.Lock()
	defer s.lock.Unlock()
	for d := range s.data {
		s.data[d] = false
	}
}

// BuildRecorderKey builds policy key in kind/name format
func BuildRecorderKey(policyType, name, namespace string) string {
	switch policyType {
	case ValidatingPolicyType:
		return ValidatingPolicyType + "/" + name
	case NamespacedValidatingPolicyType:
		return NamespacedValidatingPolicyType + "/" + name + "+" + namespace
	case ImageValidatingPolicyType:
		return ImageValidatingPolicyType + "/" + name
	case NamespacedImageValidatingPolicyType:
		return NamespacedImageValidatingPolicyType + "/" + name + "+" + namespace
	case MutatingPolicyType:
		return MutatingPolicyType + "/" + name
	case NamespacedMutatingPolicyType:
		return NamespacedMutatingPolicyType + "/" + name + "+" + namespace
	case GeneratingPolicyType:
		return GeneratingPolicyType + "/" + name
	case NamespacedGeneratingPolicyType:
		return NamespacedGeneratingPolicyType + "/" + name + "+" + namespace
	}
	return ""
}

// ParseRecorderKey parses policy key in kind/name format
func ParseRecorderKey(key string) (policyType, name, namespace string) {
	vars := strings.Split(key, "/")
	if len(vars) < 2 {
		return "", "", ""
	}

	parts := strings.Split(vars[1], "+")
	if len(parts) == 2 {
		return vars[0], parts[0], parts[1]
	}

	return vars[0], vars[1], ""
}
