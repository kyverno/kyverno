package webhook

import (
	"strings"
	"sync"
)

type Recorder struct {
	lock       sync.Mutex
	data       map[string]bool
	notifyChan chan string
}

type StateRecorder interface {
	Ready(string) (bool, bool)
	Record(string)
	Unrecord(string)
	ResetScope(func(policyType string) bool, ...string)
	Reset()
	NotifyChannel() <-chan string
}

func NewStateRecorder(notifyChan chan string) StateRecorder {
	return &Recorder{
		data:       make(map[string]bool),
		notifyChan: notifyChan,
	}
}

func (s *Recorder) NotifyChannel() <-chan string {
	return s.notifyChan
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

func (s *Recorder) Unrecord(key string) {
	if key == "" {
		return
	}
	s.lock.Lock()
	wasReady, ok := s.data[key]
	s.data[key] = false
	s.lock.Unlock()

	if s.notifyChan != nil && ok && wasReady {
		s.notifyChan <- key
	}
}

// ResetScope marks previously recorded keys matching isScope that are no longer
// in activeKeys as not-ready, without disturbing active keys or other scopes, and
// notifies listeners for each key that transitioned from ready to not-ready.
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
				s.data[k] = false
				if wasReady {
					transitioned = append(transitioned, k)
				}
			}
		}
	}
	s.lock.Unlock()

	if s.notifyChan != nil {
		for _, k := range transitioned {
			s.notifyChan <- k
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
