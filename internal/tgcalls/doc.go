// Package tgcalls implements Telegram 1:1 phone calls (the tgcalls "v2"
// protocol) on top of the gotd/td MTProto client.
//
// A phone call has two halves:
//
//   - Signaling, carried over MTProto: the Diffie-Hellman key exchange
//     (phone.requestCall / acceptCall / confirmCall), reflector/STUN/TURN
//     endpoint discovery and the encrypted control channel
//     (phone.sendSignalingData / updatePhoneCallSignalingData).
//   - Media, carried over a direct peer-to-peer ICE/DTLS/SRTP connection
//     negotiated through the signaling channel.
//
// This package owns all of the signaling half and drives a
// [github.com/pion/webrtc/v4] transport for the media half. Only audio is
// negotiated, and encoding it is left to the caller: outgoing media is written
// as RTP to the local track exposed by [Conn.AudioTrack], and incoming media is
// delivered as
// [github.com/pion/webrtc/v4.TrackRemote] values through [Conn.OnTrack].
//
// # Connectivity
//
// The transport uses direct ICE candidates (host and STUN/server-reflexive) and
// the standard TURN servers Telegram lists for the call. Telegram also offers
// relays served by its custom "reflector" protocol (tgcalls ReflectorPort), which
// is not RFC TURN; those are skipped. A peer behind carrier NAT is reached directly
// where the NAT allows it, and otherwise through Telegram's TURN servers.
//
// # Signaling protocol
//
// This package speaks the tgcalls "V2" signaling protocol (sequenced,
// uncompressed). It advertises only the library versions that select V2; it
// does not implement "V3" (gzip + SCTP-tunneled signaling).
//
// # Usage
//
// Create a [Client] bound to a *tg.Client invoker, register it on the update
// dispatcher, then place or answer calls:
//
//	calls := tgcalls.NewClient(tg.NewClient(invoker), tgcalls.Options{})
//	calls.Register(dispatcher)
//
//	calls.OnIncoming(func(in *tgcalls.IncomingCall) {
//		conn, err := in.Accept(ctx)
//		// ... use conn ...
//	})
//
//	conn, err := calls.Request(ctx, inputUser)
//
// The returned [Conn] reports connectivity through OnConnected/OnDisconnected
// and exposes the negotiated audio track.
//
// White-box note: the wire formats (DH key derivation, the signaling
// EncryptedConnection AES-CTR scheme and the JSON control messages) are
// reimplemented from the official tgcalls reference and verified against it;
// no third-party Go implementation is reused.
package tgcalls
