package mood

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// InterjectionState survives restarts; it contains no chat history or user IDs.
type InterjectionState struct {
	NextChat  time.Time   `json:"next_chat"`
	NextCare  time.Time   `json:"next_care"`
	Sent      []time.Time `json:"sent,omitempty"`
	LastReply string      `json:"last_reply,omitempty"`
}

func (s *Store) LoadInterjections() (map[string]InterjectionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := map[string]InterjectionState{}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(s.path), "interjections.json"))
	if os.IsNotExist(err) {
		return states, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &states)
	if states == nil {
		states = map[string]InterjectionState{}
	}
	return states, err
}

// SaveInterjections replaces a complete snapshot atomically, avoiding partial
// cooldown/quota files when the process stops during a write.
func (s *Store) SaveInterjections(states map[string]InterjectionState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(states)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	f, err := os.CreateTemp(dir, ".interjections-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "interjections.json"))
}
