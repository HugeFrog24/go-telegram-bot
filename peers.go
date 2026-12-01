package main

import "sync"

// peerRegistry is the Business connections the running bots of a process
// serve, by the user each is of: what tells a peer business (R4,
// peerBusiness) across every bot of the process, not only the one a
// message reaches (blind B r2 #7). Two bots of one process, each serving
// one business, would otherwise answer each other's businesses: the reply
// of the one reaches the other's chat as its business's message. Each
// bot's entries are set as its cache of a connection changes
// (putBusinessConnLocked), and leave as the connection stops being served
// or the bot stops (leave). main shares one between the bots it runs;
// NewBot gives each bot one of its own. Guarded by mu, a leaf: it is taken
// under businessConnsMu, and nothing is taken under it.
type peerRegistry struct {
	mu     sync.Mutex
	byUser map[int64]map[peerConn]bool
	byConn map[peerConn]int64
}

// peerConn is one bot's Business connection.
type peerConn struct {
	bot  *Bot
	conn string
}

// newPeerRegistry is an empty registry.
func newPeerRegistry() *peerRegistry {
	return &peerRegistry{byUser: make(map[int64]map[peerConn]bool), byConn: make(map[peerConn]int64)}
}

// set records whether bot b serves its connection conn, of user.
func (r *peerRegistry) set(b *Bot, conn string, user int64, serves bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := peerConn{bot: b, conn: conn}
	r.dropLocked(key)
	if !serves {
		return
	}
	if r.byUser[user] == nil {
		r.byUser[user] = make(map[peerConn]bool)
	}
	r.byUser[user][key] = true
	r.byConn[key] = user
}

// leave takes every connection of bot b out: it stopped.
func (r *peerRegistry) leave(b *Bot) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.byConn {
		if key.bot == b {
			r.dropLocked(key)
		}
	}
}

// dropLocked takes connection key out. The caller holds mu.
func (r *peerRegistry) dropLocked(key peerConn) {
	user, ok := r.byConn[key]
	if !ok {
		return
	}
	delete(r.byConn, key)
	delete(r.byUser[user], key)
	if len(r.byUser[user]) == 0 {
		delete(r.byUser, user)
	}
}

// peer reports whether sender is the user of a connection a bot of the
// process serves, but bot b's connection conn, which the message came
// through.
func (r *peerRegistry) peer(b *Bot, sender int64, conn string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.byUser[sender] {
		if key.bot != b || key.conn != conn {
			return true
		}
	}
	return false
}
