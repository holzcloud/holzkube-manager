// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import "encoding/json"

// StateInMemory is a copy of what the service holds, which in a dry run is the
// only place it is.
func (s *Service) StateInMemory() *State {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := s.st.Encode()
	if err != nil {
		panic(err)
	}
	out := &State{}
	if err := json.Unmarshal(data, out); err != nil {
		panic(err)
	}
	return out
}
