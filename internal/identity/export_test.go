package identity

// ToMeDTO exposes the getMe DTO conversion to the black-box tests.
func ToMeDTO(m Me) MeDTO { return toMeDTO(m) }

// RuleSignInFailed is the failed sign-in rule, for tests that read its bucket.
var RuleSignInFailed = ruleSignInFailed

// PutSession replaces a session of the in-memory store, for tests that need
// one in a state of its own.
func (m *MemStore) PutSession(s Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s.clone()
}
