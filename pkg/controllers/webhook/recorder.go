package webhook

import (
	"strings"
	"sync"
)

type Recorder struct {
	lock sync.Mutex
	data map[string]bool
	// unnotified holds the keys Reset turned false without notifying, so the status
	// controller may still hold WebhookConfigured=True for them.
	unnotified map[string]bool
	notifyChan chan string
}

type StateRecorder interface {
	Ready(string) (bool, bool)
	Record(string)
	Forget(string)
	Reset()
	NotifyChannel() <-chan string
}

func NewStateRecorder(notifyChan chan string) StateRecorder {
	return &Recorder{
		data:       make(map[string]bool),
		unnotified: make(map[string]bool),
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
	delete(s.unnotified, key)
	s.lock.Unlock()

	if s.notifyChan != nil && (!ok || !ready) {
		s.notifyChan <- key
	}
}

// Forget records a policy as not configured, so the policy status controller reports
// WebhookConfigured=False for it, including a policy that was never recorded before. It
// notifies once per transition: repeated calls stay quiet, but a key that Reset turned false
// without notifying is notified, since its persisted status may still say configured.
func (s *Recorder) Forget(key string) {
	s.lock.Lock()
	ready, ok := s.data[key]
	unnotified := s.unnotified[key]
	s.data[key] = false
	delete(s.unnotified, key)
	s.lock.Unlock()

	if s.notifyChan != nil && (!ok || ready || unnotified) {
		s.notifyChan <- key
	}
}

func (s *Recorder) Reset() {
	s.lock.Lock()
	defer s.lock.Unlock()
	for d, ready := range s.data {
		if ready {
			s.unnotified[d] = true
		}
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
