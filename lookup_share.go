package main

import (
	"math"
	"sync"
	"time"
)

// A person's shares of the lookup slot (H-C2 batch B2b, HC2-7; option A,
// the controller's ruling). Only one frame lookup runs at a time in the
// process (lookupSlots), so one person asking for lookups into heavy
// videos could hold that slot most of an hour, and with it every other
// chat's and bot's lookups (blind Task 7 r1 #1). A share of the slot is
// therefore a bucket of slot-seconds: lookupShareSize of them at most,
// refilling at lookupSharePerHour an hour, continuously.
//
// A lookup has two causes (batch B2b round 2, R2-1; blind hc2b2b #2): the
// person whose turn asks for it, its asker (turnLookupPerson), and the
// person whose video it decodes, the video's sender (videoSender). Each
// person so has two shares of the slot, of the same size and refill, in
// two ledgers (batch B2b round 3, R3-1; the blind re-check of round 2,
// the controller's ruling): the asker's share (lookupShares), which every
// lookup of the person's own turns is charged to, and the videos' share
// (lookupVideoShares), which the lookups that other people's turns make
// into the person's videos are charged to. As it frees the slot, a lookup
// is charged the time it held it, from the slot's grant to its release:
// its probe, its render and a second render at a lower quality (HC2-9)
// included; its wait for the slot is not charged. That is time by the
// clock, not CPU time: a lookup that busy CPUs slow, at its nice level
// the first to be slowed (lookupNice), holds the slot for that time and
// is charged it (blind hc2b2b #4). The hold is charged in full to the
// asker's share and, when the video's sender's is another bucket
// (shareKey), in full to that sender's videos' share too. A lookup of
// one's own video is charged to the asker's share alone: it neither reads
// nor charges the videos' share. So the lookups other people make into
// one account's videos hold the slot no longer than that account's
// videos' share lasts, and take no more than that from all the askers'
// shares together; and they leave alone what that account's own turns
// draw on, its asker's share. (Round 2 had one share for both, so
// lookups into a person's video stopped that person's own, in every chat
// and bot.)
//
// A lookup is refused before it asks for the slot when its asker's share
// is at 0 or less (errLookupShareUsed), or, for another bucket's video,
// the videos' share of its video's sender (errSenderShareUsed); one that
// starts with a little left may take a balance below 0, and the bucket
// then refills from there. The balances are read once, before the wait: a
// lookup let through runs whatever is charged to its buckets meanwhile,
// so lookups in several chats at once, one person's own (on their asker's
// share) or several askers' into one person's videos (on that person's
// videos' share), can each start on the same last slot-second. Each holds
// the slot within its own lookupDeadline, its wait included, and the slot
// is one, so the holds never overlap: those let through before a balance
// reached 0 are all done within one deadline of that. A balance so goes
// about two deadlines below 0 at most, either share's: an asker's share,
// however many chats that person asks in at once, and a videos' share,
// however many askers start lookups of one sender's videos at once.
//
// Who pays: the asker always does. Someone whose text makes other
// people's turns ask for lookups pays nothing: the bot cannot tell whose
// text moved the model (the blind re-check of round 2, R2-A). What that
// can cost the askers: their own asker's shares, for other people's
// videos by at most each video's sender's videos' share for that
// sender's videos. Lookups that a person's own turns make into that
// person's own videos have no videos' share over them: text that
// moves the model there can cost that person their whole asker's
// share, again as it refills, and each member of a group separately
// (the blind re-check of round 3, R3-B). What it can cost a
// video's sender: other people's lookups of their videos, which are
// refused in every chat and bot for as long as it is kept up, and about
// one account's share an hour keeps it up (lookups that hold the slot
// lookupSharePerHour seconds an hour, what one asker's share refills).
// Their own lookups go on. And a refusal for a videos' share comes at
// once, so whoever can ask for a lookup of someone's video can learn from
// it, for one of the call's lookups, that other people's lookups have
// used that person's videos' share up (R2-C).
//
// The numbers are constants, not configuration: the slot is the process's,
// so no one bot's config can size a share of it.
const (
	lookupShareSize    = 300.0 // slot-seconds a person's share holds at most
	lookupSharePerHour = 300.0 // slot-seconds a share refills in an hour, up to lookupShareSize
)

// lookupShareClock is the clock the shares are read off, for a lookup's
// hold and for the refill alike: the process's monotonic clock (how long
// the process has run), one for every bot, as the ledger is, and which no
// one sets. A bot's own clock is not used: the ledger is no one bot's. A
// variable for tests alone, which read the shares off a clock they move.
var lookupShareClock = RealClock{}.Monotonic

// lookupShare is one person's share: the slot-seconds left, as of the
// monotonic reading at.
type lookupShare struct {
	left float64
	at   time.Duration
}

// refilledAt is s at the monotonic reading now: refilled for the time
// since at, up to lookupShareSize. A reading that is not after at changes
// nothing.
func (s lookupShare) refilledAt(now time.Duration) lookupShare {
	if now > s.at {
		s.left = math.Min(lookupShareSize, s.left+(now-s.at).Seconds()*lookupSharePerHour/3600)
		s.at = now
	}
	return s
}

// lookupShareLedger holds the shares of one kind that are not full (the
// askers' shares: lookupShares; the videos' shares: lookupVideoShares): a
// person with no entry has a full share, and an entry that refilled to
// lookupShareSize is dropped when it is next read (left) and at anyone's
// next charge in that ledger, so after a charge its map holds only the
// people charged in it within about the hour before: in the askers'
// ledger the people who looked, in the videos' ledger those whose videos
// other people looked into. A lookup adds one entry to each at most.
type lookupShareLedger struct {
	mu sync.Mutex
	of map[videoPerson]lookupShare
}

// lookupShares is every person's asker's share of the lookup slot: what
// the lookups of that person's own turns are charged to, whoever's video
// they look into. It is one across every chat and every bot of the
// process, as the slot is: keyed as a video's place in line is
// (videoPerson, videoLine.take; shareKey), never by a bot's own limits'
// key. It is in memory alone: a restart starts everyone with a full
// share. No one is exempt, as an asker or as a video's sender: an admin
// and an owner included. In a Business chat both are the customer, whose
// message the turn answers and whose videos are watched: the account's
// own messages start no turn, and its own video is never watched
// (recordOwnerMessage).
// lookupShares.mu is a leaf: held for the map's read and write alone.
var lookupShares = &lookupShareLedger{of: map[videoPerson]lookupShare{}}

// lookupVideoShares is every person's videos' share of the lookup slot
// (batch B2b round 3, R3-1): what the lookups that other people's turns
// make into that person's videos are charged to, beside their askers' own
// shares (renderLookup). A person's own lookups never draw on it, nor
// read it: it is a second ledger, apart from lookupShares, of the same
// size and refill (lookupShareSize, lookupSharePerHour), keyed the same
// way (shareKey), one across every chat and every bot, and in memory
// alone. Its mu is a leaf too, and the two ledgers' are never held
// together.
var lookupVideoShares = &lookupShareLedger{of: map[videoPerson]lookupShare{}}

// shareKey is the bucket person's lookups are charged to in either
// ledger, as an asker (lookupShares) or as a video's sender
// (lookupVideoShares): their own, by id, or, for a sender chat's post, the
// one bucket every sender chat shares, as they share their place in the
// video line (maxSenderChatPlaces): whoever makes a few groups or channels
// gets no shares for each. All sender chats so have one asker's share and
// one videos' share between them, and a sender chat's turn looks at any
// sender chat's video as at its own: on their asker's share alone
// (renderLookup). What follows from the one bucket (blind hc2b2b #3; the
// re-check of round 2, R2-B): their asker's share only their own turns'
// lookups use up, but one group or channel can use it up for every
// other's, and until it refills every turn that answers a sender chat's
// post is refused its lookups. Their videos' share anyone draws on who
// asks for lookups of a video posted as a group or channel: once it is
// used up, every lookup of such a video is refused to everyone but a
// sender chat's own turn.
func shareKey(person videoPerson) videoPerson {
	if person.senderChat {
		person.id = 0
	}
	return person
}

// has reports whether person has any of their share left at the monotonic
// reading now: a balance above 0.
func (l *lookupShareLedger) has(person videoPerson, now time.Duration) bool {
	return l.left(person, now) > 0
}

// left is person's balance at the monotonic reading now, in slot-seconds:
// lookupShareSize for a person with no entry. It refills the entry, and
// drops one that is full again.
func (l *lookupShareLedger) left(person videoPerson, now time.Duration) float64 {
	key := shareKey(person)
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.of[key]
	if !ok {
		return lookupShareSize
	}
	s = s.refilledAt(now)
	if s.left >= lookupShareSize {
		delete(l.of, key)
		return lookupShareSize
	}
	l.of[key] = s
	return s.left
}

// charge takes held, the time a lookup held the slot, off person's share
// in this ledger at the monotonic reading now, the slot's release: in the
// askers' ledger the share of the person whose turn asked for it, in the
// videos' ledger that of the sender of another bucket's video it looked
// into (renderLookup). Nothing hands it back: a lookup whose frames the
// call later drops (a rollback, a stopped resend, a video that died
// meanwhile) held the slot all the same. It then drops every share that
// is full again.
func (l *lookupShareLedger) charge(person videoPerson, held, now time.Duration) {
	key := shareKey(person)
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.of[key]
	if !ok {
		s = lookupShare{left: lookupShareSize, at: now}
	}
	s = s.refilledAt(now)
	s.left -= max(held, 0).Seconds()
	l.of[key] = s
	for k, other := range l.of {
		if other.refilledAt(now).left >= lookupShareSize {
			delete(l.of, k)
		}
	}
}
