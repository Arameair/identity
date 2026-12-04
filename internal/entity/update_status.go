package entity

// updateStatusConsent belongs to this process and unlock session only.
type updateStatusConsent struct {
	Installation string
	Entity       string
}

func (s *Store) revokeUpdateStatusLocked() {
	s.updatesSession++
	s.updatesConsent = updateStatusConsent{}
}

func (s *Store) RevokeUpdateStatus() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revokeUpdateStatusLocked()
}

func (s *Store) EnableUpdateStatus(installation, passphrase string) error {
	s.mu.Lock()
	generation := s.updatesSession
	s.mu.Unlock()
	confirmed, err := s.ConfirmUnlockedOwner(passphrase)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.load()
	if installation == "" || err != nil || current == nil || confirmed.State != Unlocked ||
		confirmed.Entity == nil || confirmed.Entity.EntityID != current.EntityID ||
		generation != s.updatesSession || !s.Now().Before(s.until) {
		return ErrNotUsable
	}
	s.updatesConsent = updateStatusConsent{Installation: installation, Entity: current.EntityID}
	return nil
}

func (s *Store) AllowsUpdateStatus(installation, entity string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.load()
	if err != nil || current == nil || !s.Now().Before(s.until) ||
		s.updatesConsent.Installation != installation || s.updatesConsent.Entity != current.EntityID {
		s.revokeUpdateStatusLocked()
		return false
	}
	return installation != "" && entity == current.EntityID
}
