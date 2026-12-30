package parser

import "testing"

func TestHashes(t *testing.T) {
	// Reference values from systemd's test-siphash24.c:
	// https://github.com/systemd/systemd/blob/v259-stable/src/test/test-siphash24.c#L50
	in := make([]byte, 64)
	key := make([]byte, 16)
	for i := range in {
		in[i] = byte(i)
	}
	for i := range key {
		key[i] = byte(i)
	}
	if got := siphash24(in[:15], key); got != 0xa129ca6149be45e5 {
		t.Fatalf("siphash24 got %#x, want 0xa129ca6149be45e5", got)
	}

	// Reference values from lookup3.c's driver: hashlittle2 of
	// "Four score and seven years ago" with zero seeds gives
	// c=0x17770551, b=0xce7226e6.
	// https://github.com/systemd/systemd/blob/v259-stable/src/libsystemd/sd-journal/lookup3.c#L975
	got := jenkins_hash64([]byte("Four score and seven years ago"))
	if got != 0x17770551ce7226e6 {
		t.Fatalf("jenkins_hash64 got %#x, want 0x17770551ce7226e6", got)
	}
}
