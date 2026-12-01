package clients

import (
	"slices"
	"time"
)

const (
	// A node that has no stream for this long has gone away: its standing
	// rejections are forgotten. A Delta stream behind a proxy reconnects within
	// a second, and an Envoy restart takes well under this.
	ledgerTTL = 10 * time.Minute
	// The xDS port takes any client and node ID, so the ledgers are bounded.
	maxLedgers = 1024
)

// ServedVersions returns the Delta version of each named resource of the type
// in the snapshot served to the node, leaving out the names it does not hold.
type ServedVersions func(nodeID, typeURL string, names []string) map[string]string

// A rejection belongs to the Envoy that sent it, not to its stream. Envoy keeps
// what it rejected after the stream closes, and a Delta stream that a proxy
// closes when idle is reopened with the versions Envoy holds: the server may
// never send the rejected resource again, and a fresh stream would look clean.
//
// The ledger keeps, per node ID and host, the Delta rejections that name
// exactly one resource, and the next Delta stream of that Envoy starts with
// them. A rejection of several resources at once is not kept: Envoy does not
// say which of them was bad, and the server does not resend the good ones, so
// nothing would ever clear them.
//
// A carried rejection is settled by the first subscription of its type on the
// new stream, from the versions Envoy reports holding and the version the node
// is served (see stream.settle). The ledger lives in one controller process: a
// restart or a reconnect to another replica starts clean.
type ledgerKey struct {
	nodeID string
	host   string
}

type ledger struct {
	streams    int
	orphanedAt time.Time
	// standing rejections by type URL and resource name.
	rejections map[string]map[string]standing
}

// standing is the latest rejection of one resource, with every version of it
// rejected since the resource was last accepted. truncated is set once the
// oldest versions were dropped to bound the list.
type standing struct {
	rejection Rejection
	versions  []string
	truncated bool
}

// maxVersions bounds the rejected versions kept per resource.
const maxVersions = 8

// join counts a stream of the Envoy and returns copies of its standing
// rejections by type URL, oldest first. It reports false when the ledgers are
// full.
func (r *Registry) join(lk ledgerKey) (map[string][]standing, bool) {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	r.sweep(r.now())
	l := r.ledgers[lk]
	if l == nil {
		if !r.makeRoom() {
			return nil, false
		}
		l = &ledger{rejections: make(map[string]map[string]standing)}
		r.ledgers[lk] = l
	}
	l.streams++
	l.orphanedAt = time.Time{}
	carried := make(map[string][]standing, len(l.rejections))
	for typeURL, byName := range l.rejections {
		for _, held := range byName {
			carried[typeURL] = append(carried[typeURL], held.clone())
		}
		slices.SortFunc(carried[typeURL], func(a, b standing) int {
			return a.rejection.RejectedAt.Compare(b.rejection.RejectedAt)
		})
	}
	return carried, true
}

// standingOf returns a copy of the Envoy's rejection of the resource.
func (r *Registry) standingOf(lk ledgerKey, typeURL, name string) (standing, bool) {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	l := r.ledgers[lk]
	if l == nil {
		return standing{}, false
	}
	held, ok := l.rejections[typeURL][name]
	return held.clone(), ok
}

// leave uncounts a stream of the Envoy.
func (r *Registry) leave(lk ledgerKey) {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	if l := r.ledgers[lk]; l != nil {
		if l.streams > 0 {
			l.streams--
		}
		if l.streams == 0 {
			l.orphanedAt = r.now()
		}
	}
	r.sweep(r.now())
}

// record keeps a rejection of one resource for the next stream of the Envoy. A
// rejection older than the one held, from a stream answered late, only adds its
// version.
func (r *Registry) record(lk ledgerKey, typeURL string, rejection Rejection) {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	l := r.ledgers[lk]
	if l == nil {
		return
	}
	byName := l.rejections[typeURL]
	if byName == nil {
		byName = make(map[string]standing)
		l.rejections[typeURL] = byName
	}
	res := rejection.Resources[0]
	held, ok := byName[res.Name]
	if !ok && len(byName) >= maxRejections {
		var oldest string
		for n, other := range byName {
			if oldest == "" || other.rejection.RejectedAt.Before(byName[oldest].rejection.RejectedAt) {
				oldest = n
			}
		}
		delete(byName, oldest)
	}
	if !ok || !rejection.RejectedAt.Before(held.rejection.RejectedAt) {
		held.rejection = rejection.clone()
	}
	if !slices.Contains(held.versions, res.Version) {
		held.versions = append(held.versions, res.Version)
		if len(held.versions) > maxVersions {
			held.versions = held.versions[1:]
			held.truncated = true
		}
	}
	byName[res.Name] = held
}

// forgive drops the Envoy's rejection of the resource if it is the one a
// stream held. A later rejection recorded by another stream of the same Envoy
// stays.
func (r *Registry) forgive(lk ledgerKey, typeURL, name string, rejectedAt time.Time) {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	l := r.ledgers[lk]
	if l == nil {
		return
	}
	held, ok := l.rejections[typeURL][name]
	if !ok || !held.rejection.RejectedAt.Equal(rejectedAt) {
		return
	}
	l.dropRejection(typeURL, name)
}

func (l *ledger) dropRejection(typeURL, name string) {
	delete(l.rejections[typeURL], name)
	if len(l.rejections[typeURL]) == 0 {
		delete(l.rejections, typeURL)
	}
}

// sweep forgets the Envoys that have had no stream for ledgerTTL.
func (r *Registry) sweep(now time.Time) {
	for lk, l := range r.ledgers {
		if l.streams == 0 && now.Sub(l.orphanedAt) >= ledgerTTL {
			delete(r.ledgers, lk)
		}
	}
}

// makeRoom evicts the Envoy that has gone longest without a stream when the
// ledgers are full. It reports false when every ledger has a stream.
func (r *Registry) makeRoom() bool {
	if len(r.ledgers) < maxLedgers {
		return true
	}
	var oldest *ledgerKey
	for lk, l := range r.ledgers {
		if l.streams == 0 && (oldest == nil || l.orphanedAt.Before(r.ledgers[*oldest].orphanedAt)) {
			k := lk
			oldest = &k
		}
	}
	if oldest == nil {
		return false
	}
	delete(r.ledgers, *oldest)
	return true
}

// singles returns when each one-resource rejection of the stream was made, by
// type URL and resource name.
func (s *stream) singles() map[string]map[string]time.Time {
	var out map[string]map[string]time.Time
	for typeURL, t := range s.types {
		for _, rejection := range t.rejections {
			if len(rejection.Resources) != 1 {
				continue
			}
			if out == nil {
				out = make(map[string]map[string]time.Time)
			}
			if out[typeURL] == nil {
				out[typeURL] = make(map[string]time.Time)
			}
			out[typeURL][rejection.Resources[0].Name] = rejection.RejectedAt
		}
	}
	return out
}

// sync brings the Envoy's ledger in line with what a request changed on the
// stream: a new one-resource rejection is recorded unless Envoy left its
// resource unnamed, and one the stream no longer holds is forgiven.
//
// A one-resource rejection renewed by a rejection of several resources at the
// same version stays in the ledger, shadowed, until the stream no longer holds
// the resource rejected at all. A hidden one stays until the client
// unsubscribes from the resource or accepts its removal.
func (r *Registry) sync(s *stream, before map[string]map[string]time.Time, out Outcome) {
	if out.Rejection != nil && len(out.Rejection.Resources) == 1 && !out.ambiguous {
		r.record(s.ledger, out.TypeURL, *out.Rejection)
	}
	var renewed map[string]string
	if out.Rejection != nil && out.ambiguous {
		renewed = make(map[string]string, len(out.Rejection.Resources))
		for _, res := range out.Rejection.Resources {
			renewed[res.Name] = res.Version
		}
	}
	after := s.singles()
	for typeURL, byName := range before {
		for name, rejectedAt := range byName {
			if now, held := after[typeURL][name]; held && now.Equal(rejectedAt) {
				continue
			}
			if _, hidden := s.hidden[typeURL][name]; hidden {
				continue
			}
			if version, ok := renewed[name]; ok && typeURL == out.TypeURL && r.rejected(s.ledger, typeURL, name, version) {
				mark(&s.shadowed, typeURL, name, rejectedAt)
				continue
			}
			r.forgive(s.ledger, typeURL, name, rejectedAt)
		}
	}
	for typeURL, byName := range s.shadowed {
		t := s.types[typeURL]
		holds := make(map[string]bool)
		if t != nil {
			for _, rejection := range t.rejections {
				for _, res := range rejection.Resources {
					holds[res.Name] = holds[res.Name] || len(rejection.Resources) == 1
				}
			}
		}
		for name, rejectedAt := range byName {
			single, held := holds[name]
			switch {
			case !held:
				r.forgive(s.ledger, typeURL, name, rejectedAt)
			case !single:
				continue
			}
			delete(byName, name)
		}
	}
}

// rejected reports whether the Envoy rejected the version of the resource
// since it last accepted one.
func (r *Registry) rejected(lk ledgerKey, typeURL, name, version string) bool {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	l := r.ledgers[lk]
	if l == nil {
		return false
	}
	held, ok := l.rejections[typeURL][name]
	return ok && slices.Contains(held.versions, version)
}

// carry starts the stream with the Envoy's standing rejections. They wait for
// the first subscription of their type.
func (r *Registry) carry(s *stream, carried map[string][]standing) {
	for typeURL, rejections := range carried {
		if s.defaultTypeURL != "" && typeURL != s.defaultTypeURL {
			continue
		}
		t := s.types[typeURL]
		if t == nil {
			t = &typeState{awaitingFirstResponse: true}
			s.types[typeURL] = t
		}
		if t.unsettled == nil {
			t.unsettled = make(map[string]standing)
		}
		for _, held := range rejections {
			t.unsettled[held.rejection.Resources[0].Name] = held
			t.restore(held.rejection)
		}
	}
}

// settle decides the carried rejections of the type when the stream first
// subscribes to it, from the versions Envoy reports holding and the versions
// the node is served now. It returns the names it dropped as accepted and the
// ones it hid. A hidden rejection stays in the ledger and comes back if the
// stream is sent the resource.
//
//   - The node is not served the resource: hidden.
//   - Envoy holds the served or the rejected version of anything but a secret:
//     Envoy reports the last version of a listener, cluster or route it
//     accepted, so it is good. The server sends nothing. Dropped.
//   - Envoy holds a version of a secret it rejected: Envoy reports a secret it
//     rejected as held once it was sent again, so this proves nothing. Kept.
//   - Envoy holds the served version of a secret and never rejected it: Envoy
//     uses it, but the rejected version may still be the last one it was sent,
//     and Envoy does not load a secret again when it is sent the same one.
//     Hidden. Kept if older versions were dropped from the list, since the one
//     held may be one of them.
//   - Otherwise the server sends the served version and the verdict decides.
func (r *Registry) settle(
	s *stream, t *typeState, typeURL string, initial map[string]string,
) (accepted, hidden []string) {
	var served map[string]string
	if r.served != nil {
		names := make([]string, 0, len(t.unsettled))
		for name := range t.unsettled {
			names = append(names, name)
		}
		served = r.served(s.info.NodeID, typeURL, names)
	}
	rejected := make(map[string]string, len(t.unsettled))
	for _, rejection := range t.rejections {
		if len(rejection.Resources) == 1 {
			rejected[rejection.Resources[0].Name] = rejection.Resources[0].Version
		}
	}
	for name, held := range t.unsettled {
		last, ok := rejected[name]
		if !ok {
			continue
		}
		version, isServed := served[name]
		holds, reported := initial[name]
		switch {
		case r.served != nil && !isServed:
			hidden = append(hidden, name)
		case !reported:
		case typeURL != secretTypeURL:
			if (isServed && holds == version) || holds == last {
				accepted = append(accepted, name)
			}
		case slices.Contains(held.versions, holds):
		case isServed && holds == version && !held.truncated:
			hidden = append(hidden, name)
		}
	}
	t.unsettled = nil
	t.release(nameSet(accepted))
	for _, name := range hidden {
		mark(&s.hidden, typeURL, name, t.unsettledAt(name))
	}
	t.release(nameSet(hidden))
	return accepted, hidden
}

// unsettledAt returns when the stream's one-resource rejection of the
// resource was made.
func (t *typeState) unsettledAt(name string) time.Time {
	for _, rejection := range t.rejections {
		if len(rejection.Resources) == 1 && rejection.Resources[0].Name == name {
			return rejection.RejectedAt
		}
	}
	return time.Time{}
}

// reveal brings back the hidden rejections of the resources a response sends.
func (r *Registry) reveal(s *stream, t *typeState, resp Response) {
	hidden := s.hidden[resp.TypeURL]
	if len(hidden) == 0 {
		return
	}
	for _, res := range resp.Resources {
		if _, ok := hidden[res.Name]; !ok {
			continue
		}
		delete(hidden, res.Name)
		if held, ok := r.standingOf(s.ledger, resp.TypeURL, res.Name); ok {
			t.restore(held.rejection)
		}
	}
}

// unhide forgives the hidden rejections of the named resources: the client
// unsubscribed from them, or accepted their removal.
func (r *Registry) unhide(s *stream, typeURL string, names map[string]struct{}) {
	hidden := s.hidden[typeURL]
	if len(hidden) == 0 || len(names) == 0 {
		return
	}
	for name, rejectedAt := range hidden {
		if _, ok := names[name]; ok {
			delete(hidden, name)
			r.forgive(s.ledger, typeURL, name, rejectedAt)
		}
	}
}

// restore puts a rejection kept in the ledger back on the stream, in the
// order the rejections were made, so that the stream evicts the oldest first.
func (t *typeState) restore(rejection Rejection) {
	t.add(rejection)
	i := len(t.rejections) - 1
	for ; i > 0 && t.rejections[i-1].RejectedAt.After(rejection.RejectedAt); i-- {
		t.rejections[i] = t.rejections[i-1]
	}
	t.rejections[i] = rejection
}

func mark(set *map[string]map[string]time.Time, typeURL, name string, at time.Time) {
	if *set == nil {
		*set = make(map[string]map[string]time.Time)
	}
	if (*set)[typeURL] == nil {
		(*set)[typeURL] = make(map[string]time.Time)
	}
	(*set)[typeURL][name] = at
}

func (h standing) clone() standing {
	h.rejection = h.rejection.clone()
	h.versions = slices.Clone(h.versions)
	return h
}
