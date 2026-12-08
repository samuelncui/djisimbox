package tgcalls

import (
	"bytes"
	"testing"
)

// TestSignalingResendIsAckedButNotRedelivered: tgcalls resends a message until it
// is acknowledged; the copy must be acknowledged again but delivered only once.
func TestSignalingResendIsAckedButNotRedelivered(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 256)
	sender := newSignalingEncryption(key, true)
	receiver := newSignalingEncryption(key, false)

	packet, err := sender.encryptMessage([]byte(`{"@type":"MediaState"}`))
	if err != nil {
		t.Fatal(err)
	}
	first, err := receiver.decryptMessages(packet)
	if err != nil || len(first) != 1 {
		t.Fatalf("first copy: %d messages, err %v", len(first), err)
	}
	again, err := receiver.decryptMessages(packet)
	if err != nil || len(again) != 0 {
		t.Fatalf("resent copy: %d messages, err %v", len(again), err)
	}
	if acks := receiver.drainAcks(); len(acks) != 2 {
		t.Fatalf("want both copies acknowledged, got %v", acks)
	}
}
