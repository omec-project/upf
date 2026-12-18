// SPDX-License-Identifier: Apache-2.0
// Copyright 2022-present Open Networking Foundation

package pfcpiface

import (
	"sync"

	"github.com/omec-project/upf-epc/logger"
)

type InMemoryStore struct {
	// sessions stores all PFCP sessions.
	// sync.Map is optimized for case when multiple goroutines
	// read, write, and overwrite entries for disjoint sets of keys.
	sessions sync.Map
}

func NewInMemoryStore() *InMemoryStore {
	return &InMemoryStore{}
}

func (i *InMemoryStore) GetAllSessions() []PFCPSession {
	sessions := i.allSessionsQuietly()

	logger.PfcpLog.Debugw("got all PFCP sessions from local store", "sessions", sessions)

	return sessions
}

// allSessionsQuietly is GetAllSessions without its log line, for lawful interception, which
// reads sessions on its own account with no PFCP request behind it: logged, those reads would
// put the sessions of whoever is being intercepted into the general log at the moments the
// interception plane looks at them (see quietSessions).
func (i *InMemoryStore) allSessionsQuietly() []PFCPSession {
	sessions := make([]PFCPSession, 0)

	i.sessions.Range(func(key, value any) bool {
		v := value.(PFCPSession)
		sessions = append(sessions, v)
		return true
	})

	return sessions
}

func (i *InMemoryStore) PutSession(session PFCPSession) error {
	if session.localSEID == 0 {
		return ErrInvalidArgument("session.localSEID", session.localSEID)
	}

	i.sessions.Store(session.localSEID, session)

	logger.PfcpLog.Debugw("saved PFCP sessions to local store", "session", session)

	return nil
}

func (i *InMemoryStore) DeleteSession(fseid uint64) error {
	i.sessions.Delete(fseid)

	logger.PfcpLog.With("F-SEID", fseid).Debugln("PFCP session removed from local store")

	return nil
}

func (i *InMemoryStore) DeleteAllSessions() bool {
	i.sessions.Range(func(key, value any) bool {
		i.sessions.Delete(key)
		return true
	})

	logger.PfcpLog.Debugln("all PFCP sessions removed from local store")

	return true
}

func (i *InMemoryStore) GetSession(fseid uint64) (PFCPSession, bool) {
	session, ok := i.sessionQuietly(fseid)
	if !ok {
		return PFCPSession{}, false
	}

	logger.PfcpLog.Debugw("Got PFCP session from local store", "session", session)

	return session, ok
}

// sessionQuietly is GetSession without its log line, for the reason allSessionsQuietly gives.
func (i *InMemoryStore) sessionQuietly(fseid uint64) (PFCPSession, bool) {
	sess, ok := i.sessions.Load(fseid)
	if !ok {
		return PFCPSession{}, false
	}

	session, ok := sess.(PFCPSession)
	if !ok {
		return PFCPSession{}, false
	}

	return session, true
}
