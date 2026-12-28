package streamcontent

// Streams counts active streams per session, so a session's replies complete
// only when its last stream stops, even when nested streams share the session.
// The zero value is ready to use.
type Streams struct {
	active     map[string]int
	identified map[streamScope]struct{}
}

func (s *Streams) Start(sessionID, streamID string) {
	if streamID != "" {
		if s.identified == nil {
			s.identified = make(map[streamScope]struct{})
		}
		s.identified[streamScope{sessionID, streamID}] = struct{}{}
	}
	if s.active == nil {
		s.active = make(map[string]int)
	}
	s.active[sessionID]++
}

// Stop reports whether the session is finished and whether the stop should be
// handled. A failed setup can stop a nested run before it ever starts; that
// stop must not consume an active parent's start.
func (s *Streams) Stop(sessionID, streamID string) (finished, handle bool) {
	if streamID != "" {
		scope := streamScope{sessionID, streamID}
		if _, ok := s.identified[scope]; !ok && len(s.active) > 0 {
			return false, false
		}
		delete(s.identified, scope)
	}
	if s.active[sessionID] > 1 {
		s.active[sessionID]--
		return false, true
	}
	delete(s.active, sessionID)
	if streamID == "" {
		// A synthesized stop has no wire identity.
		for scope := range s.identified {
			if scope.sessionID == sessionID {
				delete(s.identified, scope)
			}
		}
	}
	return true, true
}

func (s *Streams) Reset() {
	clear(s.active)
	clear(s.identified)
}
