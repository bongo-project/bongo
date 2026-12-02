package store

// OpenUser returns the user's database without keeping it pinned. Tests use it
// where production code would hold a pin through acquire; it must not be used
// to test eviction safety.
func (m *MetadataManager) OpenUser(userID string) (*UserIndex, error) {
	idx, release, err := m.acquire(userID, false)
	if err != nil {
		return nil, err
	}
	release()
	return idx, nil
}
