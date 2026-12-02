package clients

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	secretType = "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret"

	badKeyError = "Failed to load private key from <inline>, " +
		"Cause: error:0b000073:X.509 certificate routines:OPENSSL_internal:KEY_TYPE_MISMATCH"
)

var nextID int64 = 100

// open opens a Delta ADS stream of the Envoy and has it report its node.
func open(r *Registry, host string) Key {
	nextID++
	key := Key{Protocol: Delta, ID: nextID}
	r.Open(key, "", &Info{Address: "10.0.0.7:41001"})
	r.Update(key, &Info{NodeID: "one", Host: host, Version: "v1.40.2"})
	return key
}

// reconnect closes the stream and opens the next one of the same Envoy, as a
// proxy does with an idle Delta stream.
func reconnect(r *Registry, from Key) Key {
	r.Delete(from)
	return open(r, "")
}

// subscribe is the first request of a type on a stream, with the versions the
// client holds.
func subscribe(r *Registry, key Key, typeURL string, holds ...string) {
	initial := map[string]string{}
	for _, ref := range refs(holds...) {
		initial[ref.Name] = ref.Version
	}
	r.RequestReceived(key, Request{TypeURL: typeURL, Subscribes: true, InitialVersions: initial})
}

// rejectOne has the client reject a response that carries one resource.
func rejectOne(r *Registry, key Key, typeURL, nonce, ref string) {
	r.ResponseSent(key, Response{TypeURL: typeURL, Nonce: nonce, Version: nonce, Resources: refs(ref)})
	text := badKeyError
	if typeURL == listenerType {
		text = badListenerError
	}
	r.RequestReceived(key, nack(typeURL, nonce, text))
}

func ack(r *Registry, key Key, typeURL, nonce string, resources ...string) Outcome {
	r.ResponseSent(key, Response{TypeURL: typeURL, Nonce: nonce, Version: nonce, Resources: refs(resources...)})
	return r.RequestReceived(key, Request{TypeURL: typeURL, Nonce: nonce})
}

// tracks reports whether the stream knows the type at all.
func tracks(r *Registry, key Key, typeURL string) bool {
	for _, c := range r.List() {
		if c.ID != key.ID || c.Protocol != key.Protocol {
			continue
		}
		for _, s := range c.Types {
			if s.TypeURL == typeURL {
				return true
			}
		}
	}
	return false
}

func rejectedOn(t *testing.T, r *Registry, key Key, typeURL string) []string {
	t.Helper()
	if !tracks(r, key, typeURL) {
		return []string{}
	}
	return rejectedNames(statusOf(t, r, key, typeURL))
}

// servedAs makes the registry see the node served the given name@version refs.
func servedAs(r *Registry, served ...string) {
	versions := map[string]string{}
	for _, ref := range refs(served...) {
		versions[ref.Name] = ref.Version
	}
	r.SetServedVersions(func(_, _ string, names []string) map[string]string {
		out := map[string]string{}
		for _, name := range names {
			if v, ok := versions[name]; ok {
				out[name] = v
			}
		}
		return out
	})
}

func TestRejectionOfOneResourceIsCarriedIntoTheNextStream(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/bad@2")
	want := statusOf(t, r, deltaKey, listenerType).Rejections

	next := reconnect(r, deltaKey)

	assert.Equal(t, want, statusOf(t, r, next, listenerType).Rejections)
}

func TestCarriedRejectionIsClearedByAckOfAnotherVersion(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/bad@2")
	next := reconnect(r, deltaKey)
	subscribe(r, next, listenerType, "default/bad@1")

	out := ack(r, next, listenerType, "2", "default/bad@3")

	assert.Equal(t, cleared(listenerType, ReasonAccepted, "default/bad"), out.Cleared)
	assert.Empty(t, rejectedOn(t, r, reconnect(r, next), listenerType))
}

// Envoy re-validates a listener it is sent again, so its ACK of the version it
// rejected means the version is good now, for example after its secret was
// fixed in place.
func TestListenerAckOfTheRejectedVersionClearsTheRejection(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/bad@2")

	out := ack(r, deltaKey, listenerType, "2", "default/bad@2")

	assert.Equal(t, cleared(listenerType, ReasonAccepted, "default/bad"), out.Cleared)
}

// Envoy 1.39 answers a secret it rejected with an ACK when the same version is
// sent again, and keeps failing the handshakes that need it.
func TestSecretAckOfTheRejectedVersionClearsNothing(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")

	out := ack(r, deltaKey, secretType, "2", "certs/bad@k1")
	assert.Empty(t, out.Cleared)
	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, deltaKey, secretType))

	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/bad@k0")
	out = ack(r, next, secretType, "3", "certs/bad@k1")
	assert.Empty(t, out.Cleared)

	next = reconnect(r, next)
	subscribe(r, next, secretType, "certs/bad@k1")
	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, next, secretType))
}

// Envoy does not report a secret it never accepted, and still ACKs the
// rejected version when it is sent again.
func TestSecretAckFromAnEnvoyThatReportedNoVersionClearsNothing(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)

	out := ack(r, next, secretType, "2", "certs/bad@k1")

	assert.Empty(t, out.Cleared)
	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, next, secretType))
}

func TestSecretAckOfANewVersionClearsTheRejection(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/bad@k1")

	out := ack(r, next, secretType, "2", "certs/bad@k2")

	assert.Equal(t, cleared(secretType, ReasonAccepted, "certs/bad"), out.Cleared)
}

// The server sends nothing for a resource the client holds at the served
// version, so a rejection of another version is dropped when the stream opens.
func TestRejectionOfARolledBackVersionIsDroppedWhenEnvoyHoldsTheServedOne(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/https@2")
	servedAs(r, "default/https@1")

	next := reconnect(r, deltaKey)
	assert.Equal(t, []string{"default/https"}, rejectedOn(t, r, next, listenerType))
	subscribe(r, next, listenerType, "default/https@1")

	assert.Empty(t, rejectedOn(t, r, next, listenerType))
	assert.Empty(t, rejectedOn(t, r, reconnect(r, next), listenerType))
}

// Envoy accepted the fix, but the stream closed before its ACK arrived.
func TestRejectionIsDroppedWhenEnvoyHoldsTheFixFromALostAck(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	servedAs(r, "certs/bad@k2")

	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/bad@k2")

	assert.Empty(t, rejectedOn(t, r, next, secretType))
}

// Another Envoy with the same node ID and no host accepted the listener.
func TestListenerHeldAtTheRejectedVersionIsDropped(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/https@2")
	servedAs(r, "default/https@2")

	next := reconnect(r, deltaKey)
	subscribe(r, next, listenerType, "default/https@2")

	assert.Empty(t, rejectedOn(t, r, next, listenerType))
}

func TestRejectionStaysWhileTheServerResendsTheRejectedVersion(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/https@2")
	servedAs(r, "default/https@2")

	next := reconnect(r, deltaKey)
	subscribe(r, next, listenerType, "default/https@1")

	assert.Equal(t, []string{"default/https"}, rejectedOn(t, r, next, listenerType))
}

// Envoy does not say which secret of a response was bad. The server does not
// resend the good ones, so a carried rejection of them would never clear.
func TestRejectionOfSeveralResourcesIsNotCarried(t *testing.T) {
	r, _ := newTestRegistry(t)
	r.ResponseSent(deltaKey, Response{
		TypeURL: secretType, Nonce: "1", Version: "1", Resources: refs("certs/bad@k1", "certs/good@g1"),
	})
	r.RequestReceived(deltaKey, nack(secretType, "1", badKeyError))

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

// An unsubscribe that leaves one resource of an unnamed rejection does not
// make it the bad one.
func TestRejectionNarrowedByUnsubscribeIsNotCarried(t *testing.T) {
	r, _ := newTestRegistry(t)
	r.ResponseSent(deltaKey, Response{
		TypeURL: secretType, Nonce: "1", Version: "1", Resources: refs("certs/bad@k1", "certs/good@g1"),
	})
	r.RequestReceived(deltaKey, Request{TypeURL: secretType, Unsubscribed: []string{"certs/bad"}})
	r.RequestReceived(deltaKey, nack(secretType, "1", badKeyError))
	require.Equal(t, []string{"certs/good"}, rejectedOn(t, r, deltaKey, secretType))

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

// A rejection renewed as part of an unnamed one no longer blames the resource.
func TestRejectionRenewedAmongSeveralIsForgotten(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	r.ResponseSent(deltaKey, Response{
		TypeURL: secretType, Nonce: "2", Version: "2", Resources: refs("certs/bad@k2", "certs/other@o1"),
	})
	r.RequestReceived(deltaKey, nack(secretType, "2", badKeyError))

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

func TestRemovedResourceIsNotCarried(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	r.ResponseSent(deltaKey, Response{TypeURL: secretType, Nonce: "2", Version: "2", Removed: []string{"certs/bad"}})
	r.RequestReceived(deltaKey, Request{TypeURL: secretType, Nonce: "2"})

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

func TestUnsubscribedResourceIsNotCarried(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	r.RequestReceived(deltaKey, Request{TypeURL: secretType, Unsubscribed: []string{"certs/bad"}})

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

// A resource the node is not served when the type is subscribed is not
// shown, but the Envoy still holds the rejection if the node is served it again.
func TestRejectionOfAResourceTheNodeIsNotServedIsHiddenButKept(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")

	servedAs(r)
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)
	assert.Empty(t, rejectedOn(t, r, next, secretType))

	servedAs(r, "certs/bad@k1")
	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, reconnect(r, next), secretType))
}

// The node is served the resource again while the stream is open, and Envoy
// answers the rejected version with an ACK.
func TestHiddenRejectionComesBackWhenTheResourceIsSent(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	servedAs(r)
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)

	ack(r, next, secretType, "1", "certs/bad@k1")

	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, next, secretType))
}

func TestUnsubscribeFromAHiddenResourceForgetsIt(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	servedAs(r)
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)

	r.RequestReceived(next, Request{TypeURL: secretType, Unsubscribed: []string{"certs/bad"}})

	servedAs(r, "certs/bad@k1")
	assert.Empty(t, rejectedOn(t, r, reconnect(r, next), secretType))
}

func TestAcceptedRemovalOfAHiddenResourceForgetsIt(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	servedAs(r)
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/bad@k1")

	r.ResponseSent(next, Response{TypeURL: secretType, Nonce: "1", Version: "1", Removed: []string{"certs/bad"}})
	r.RequestReceived(next, Request{TypeURL: secretType, Nonce: "1"})

	servedAs(r, "certs/bad@k1")
	assert.Empty(t, rejectedOn(t, r, reconnect(r, next), secretType))
}

// Envoy reports the first rejected version as held once it answered it with an
// ACK, and the node is rolled back to it after a second rejection.
func TestRollbackToAnEarlierRejectedSecretKeepsTheRejection(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	ack(r, deltaKey, secretType, "2", "certs/bad@k1")
	rejectOne(r, deltaKey, secretType, "3", "certs/bad@k2")
	servedAs(r, "certs/bad@k1")

	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/bad@k1")

	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, next, secretType))
}

// The node is served another version between the first request of the stream
// and the subscription of the type.
func TestSettleUsesTheVersionServedAtSubscription(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/https@2")
	servedAs(r, "default/https@2")
	next := reconnect(r, deltaKey)

	servedAs(r, "default/https@1")
	subscribe(r, next, listenerType, "default/https@1")

	assert.Empty(t, rejectedOn(t, r, next, listenerType))
}

// A rejection of several resources at once that names a resource at the
// version Envoy rejected alone does not clear it.
func TestRejectionRenewedAmongSeveralAtTheSameVersionIsKept(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)

	r.ResponseSent(next, Response{
		TypeURL: secretType, Nonce: "1", Version: "1", Resources: refs("certs/bad@k1", "certs/other@o1"),
	})
	r.RequestReceived(next, nack(secretType, "1", badKeyError))

	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, reconnect(r, next), secretType))
}

// Two streams of an Envoy reject two versions, and the older verdict is
// recorded last. The newer rejection stays.
func TestLateRejectionDoesNotReplaceANewerOne(t *testing.T) {
	r, clock := newTestRegistry(t)
	older := Rejection{RejectedAt: clock.now, Resources: refs("certs/s@k1")}
	newer := Rejection{RejectedAt: clock.advance(time.Second), Resources: refs("certs/s@k2")}
	r.record(ledgerKey{nodeID: "one"}, secretType, newer)
	r.record(ledgerKey{nodeID: "one"}, secretType, older)

	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)
	rejections := statusOf(t, r, next, secretType).Rejections
	require.Len(t, rejections, 1)
	assert.Equal(t, refs("certs/s@k2"), rejections[0].Resources)
}

// The node was rolled back to a secret Envoy accepted. Envoy uses it, but it
// was last sent the rejected one and would answer that one with an ACK again.
func TestRollbackToAnAcceptedSecretHidesTheRejectionUntilTheBadOneIsSent(t *testing.T) {
	r, _ := newTestRegistry(t)
	ack(r, deltaKey, secretType, "1", "certs/s@good")
	rejectOne(r, deltaKey, secretType, "2", "certs/s@bad")
	servedAs(r, "certs/s@good")

	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/s@good")
	assert.Empty(t, rejectedOn(t, r, next, secretType))

	ack(r, next, secretType, "1", "certs/s@bad")
	assert.Equal(t, []string{"certs/s"}, rejectedOn(t, r, next, secretType))
}

// Envoy reports the last listener it accepted, even one it rejected before.
func TestListenerHeldAtAnEarlierRejectedVersionIsDropped(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/https@1")
	rejectOne(r, deltaKey, listenerType, "2", "default/https@2")
	servedAs(r, "default/https@1")

	next := reconnect(r, deltaKey)
	subscribe(r, next, listenerType, "default/https@1")

	assert.Empty(t, rejectedOn(t, r, next, listenerType))
}

// Envoy loads a secret that differs from the last one it was sent.
func TestSecretAckOfAnEarlierRejectedVersionClearsTheRejection(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/s@k1")
	rejectOne(r, deltaKey, secretType, "2", "certs/s@k2")

	out := ack(r, deltaKey, secretType, "3", "certs/s@k1")

	assert.Equal(t, cleared(secretType, ReasonAccepted, "certs/s"), out.Cleared)
	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

// renewAmongSeveral has the client reject the resource again together with
// another one.
func renewAmongSeveral(r *Registry, key Key, nonce, ref string) {
	r.ResponseSent(key, Response{
		TypeURL: secretType, Nonce: nonce, Version: nonce, Resources: refs(ref, "certs/other@o1"),
	})
	r.RequestReceived(key, nack(secretType, nonce, badKeyError))
}

func TestUnsubscribeAfterARenewalAmongSeveralForgetsTheResource(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	renewAmongSeveral(r, deltaKey, "2", "certs/bad@k1")

	r.RequestReceived(deltaKey, Request{TypeURL: secretType, Unsubscribed: []string{"certs/bad"}})

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

func TestAckAfterARenewalAmongSeveralForgetsTheResource(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	renewAmongSeveral(r, deltaKey, "2", "certs/bad@k1")

	ack(r, deltaKey, secretType, "3", "certs/bad@k2")

	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), secretType))
}

// A stream that hid a rejection accepts the removal of the resource after
// another stream of the Envoy rejected a newer version of it.
func TestLateRemovalOfAHiddenResourceKeepsANewerRejection(t *testing.T) {
	r, clock := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/s@k1")
	servedAs(r)
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/s@k1")
	r.ResponseSent(next, Response{TypeURL: secretType, Nonce: "1", Version: "1", Removed: []string{"certs/s"}})

	other := open(r, "")
	subscribe(r, other, secretType)
	clock.advance(time.Second)
	rejectOne(r, other, secretType, "1", "certs/s@k2")
	r.RequestReceived(next, Request{TypeURL: secretType, Nonce: "1"})
	r.Delete(next)

	servedAs(r, "certs/s@k2")
	assert.Equal(t, []string{"certs/s"}, rejectedOn(t, r, reconnect(r, other), secretType))
}

// Envoy may hold one of the versions dropped from the bounded list.
func TestSecretHeldAtAVersionDroppedFromTheListKeepsTheRejection(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/s@k0")
	ack(r, deltaKey, secretType, "2", "certs/s@k0")
	for i := 1; i <= maxVersions; i++ {
		rejectOne(r, deltaKey, secretType, strconv.Itoa(i+2), "certs/s@k"+strconv.Itoa(i))
	}
	servedAs(r, "certs/s@k0")

	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType, "certs/s@k0")

	assert.Equal(t, []string{"certs/s"}, rejectedOn(t, r, next, secretType))
}

func TestRevealedRejectionTakesItsPlaceByAge(t *testing.T) {
	r, clock := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/old@k1")
	servedAs(r)
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)
	clock.advance(time.Second)
	rejectOne(r, next, secretType, "1", "certs/new@k1")

	r.ResponseSent(next, Response{TypeURL: secretType, Nonce: "2", Version: "2", Resources: refs("certs/old@k1")})

	rejections := statusOf(t, r, next, secretType).Rejections
	require.Len(t, rejections, 2)
	assert.Equal(t, "certs/old", rejections[0].Resources[0].Name)
}

// The rejections that fill a stream are carried oldest first, so the next one
// evicts the oldest.
func TestCarriedRejectionsKeepTheirOrder(t *testing.T) {
	r, clock := newTestRegistry(t)
	for i := range maxRejections {
		clock.advance(time.Second)
		rejectOne(r, deltaKey, secretType, strconv.Itoa(i+1), "certs/s"+strconv.Itoa(i)+"@k1")
	}
	next := reconnect(r, deltaKey)
	subscribe(r, next, secretType)

	clock.advance(time.Second)
	rejectOne(r, next, secretType, "1", "certs/new@k1")

	names := rejectedOn(t, r, next, secretType)
	assert.NotContains(t, names, "certs/s0")
	assert.Contains(t, names, "certs/s"+strconv.Itoa(maxRejections-1))
}

// A stream whose carried rejections were all dropped reads as one waiting for
// its first response, like any stream of an Envoy that holds what it is served.
func TestSettledTypeWaitsForItsFirstResponse(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, listenerType, "1", "default/https@2")
	servedAs(r, "default/https@1")
	next := reconnect(r, deltaKey)
	subscribe(r, next, listenerType, "default/https@1")

	assert.True(t, statusOf(t, r, next, listenerType).AwaitingFirstResponse)
}

// A late ACK on one stream of an Envoy does not forgive a newer rejection that
// another stream of it recorded.
func TestLateAckOnOneStreamKeepsTheNewerRejectionOfAnother(t *testing.T) {
	r, clock := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/s@k1")
	r.ResponseSent(deltaKey, Response{TypeURL: secretType, Nonce: "2", Version: "2", Resources: refs("certs/s@k2")})

	other := open(r, "")
	subscribe(r, other, secretType, "certs/s@k0")
	clock.advance(time.Second)
	rejectOne(r, other, secretType, "1", "certs/s@k3")

	r.RequestReceived(deltaKey, Request{TypeURL: secretType, Nonce: "2"})
	r.Delete(deltaKey)

	assert.Equal(t, []string{"certs/s"}, rejectedOn(t, r, reconnect(r, other), secretType))
}

func TestSotWStreamTakesNoPartInCarrying(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")

	sotw := Key{Protocol: SotW, ID: 50}
	r.Open(sotw, "", &Info{})
	r.Update(sotw, &Info{NodeID: "one"})
	assert.False(t, tracks(r, sotw, secretType))

	r.ResponseSent(sotwKey, Response{TypeURL: listenerType, Nonce: "1", Version: "7"})
	r.RequestReceived(sotwKey, sotwNack("1", badListenerError))
	assert.Empty(t, rejectedOn(t, r, reconnect(r, deltaKey), listenerType))
}

// A stream for one type does not show rejections of the others.
func TestSingleTypeStreamCarriesOnlyItsType(t *testing.T) {
	r, _ := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	rejectOne(r, deltaKey, listenerType, "2", "default/bad@2")

	lds := Key{Protocol: Delta, ID: 60}
	r.Open(lds, listenerType, &Info{})
	r.Update(lds, &Info{NodeID: "one"})

	assert.False(t, tracks(r, lds, secretType))
	assert.Equal(t, []string{"default/bad"}, rejectedOn(t, r, lds, listenerType))
}

// An Envoy does not change its node on a stream. One that does leaves the
// ledger instead of mixing two histories.
func TestStreamThatChangesItsNodeLeavesTheLedger(t *testing.T) {
	r, _ := newTestRegistry(t)
	two := Key{Protocol: Delta, ID: 70}
	r.Open(two, "", &Info{})
	r.Update(two, &Info{NodeID: "two"})
	rejectOne(r, two, secretType, "1", "certs/two@k1")
	r.Delete(two)

	r.Update(deltaKey, &Info{NodeID: "two"})
	assert.False(t, tracks(r, deltaKey, secretType))

	rejectOne(r, deltaKey, listenerType, "5", "default/bad@2")
	again := Key{Protocol: Delta, ID: 71}
	r.Open(again, "", &Info{})
	r.Update(again, &Info{NodeID: "two"})
	assert.Equal(t, []string{"certs/two"}, rejectedOn(t, r, again, secretType))
	assert.Empty(t, rejectedOn(t, r, again, listenerType))
}

// Instances that share a node ID tell themselves apart by host.
func TestRejectionIsCarriedOnlyToTheSameHost(t *testing.T) {
	r := NewRegistry()
	a := open(r, "edge-a")
	rejectOne(r, a, secretType, "1", "certs/bad@k1")

	assert.False(t, tracks(r, open(r, "edge-b"), secretType))

	r.Delete(a)
	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, open(r, "edge-a"), secretType))
}

func TestRejectionIsCarriedWhileAnotherStreamOfTheEnvoyIsOpen(t *testing.T) {
	r, clock := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	second := open(r, "")
	r.Delete(deltaKey)

	clock.advance(2 * ledgerTTL)

	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, reconnect(r, second), secretType))
}

func TestEnvoyWithoutStreamIsForgottenAfterTTL(t *testing.T) {
	r, clock := newTestRegistry(t)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	r.Delete(deltaKey)

	clock.advance(ledgerTTL)

	assert.False(t, tracks(r, open(r, ""), secretType))
}

func TestLedgersAreBounded(t *testing.T) {
	r := NewRegistry()
	for i := range maxLedgers + 10 {
		key := Key{Protocol: Delta, ID: int64(i)}
		r.Open(key, "", &Info{})
		r.Update(key, &Info{NodeID: "n" + strconv.Itoa(i)})
		if i%2 == 0 {
			r.Delete(key)
		}
	}
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	assert.LessOrEqual(t, len(r.ledgers), maxLedgers)
}

// A stream refused a ledger does not count against the stream that gets one
// for the same Envoy later.
func TestStreamRefusedALedgerDoesNotUncountAnother(t *testing.T) {
	r, clock := newTestRegistry(t)
	for i := 1; len(r.ledgers) < maxLedgers; i++ {
		key := Key{Protocol: Delta, ID: int64(1000 + i)}
		r.Open(key, "", &Info{})
		r.Update(key, &Info{NodeID: "full" + strconv.Itoa(i)})
	}
	refused := Key{Protocol: Delta, ID: 9000}
	r.Open(refused, "", &Info{})
	r.Update(refused, &Info{NodeID: "late"})

	r.Delete(Key{Protocol: Delta, ID: 1001})
	clock.advance(ledgerTTL)
	joined := Key{Protocol: Delta, ID: 9001}
	r.Open(joined, "", &Info{})
	r.Update(joined, &Info{NodeID: "late"})
	rejectOne(r, joined, secretType, "1", "certs/bad@k1")

	r.Delete(refused)
	clock.advance(ledgerTTL)
	next := Key{Protocol: Delta, ID: 9002}
	r.Open(next, "", &Info{})
	r.Update(next, &Info{NodeID: "late"})

	assert.Equal(t, []string{"certs/bad"}, rejectedOn(t, r, next, secretType))
}

func TestCarriedRejectionKeepsWhenItWasMade(t *testing.T) {
	r, clock := newTestRegistry(t)
	rejectedAt := clock.advance(time.Second)
	rejectOne(r, deltaKey, secretType, "1", "certs/bad@k1")
	clock.advance(time.Minute)

	status := statusOf(t, r, reconnect(r, deltaKey), secretType)

	require.Len(t, status.Rejections, 1)
	assert.Equal(t, rejectedAt, status.Rejections[0].RejectedAt)
	assert.Equal(t, badKeyError, status.Rejections[0].Error)
}
