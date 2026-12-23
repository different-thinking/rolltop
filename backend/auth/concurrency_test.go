// File overview: Tests for the bound on simultaneous password hashing.

package auth

import (
	"errors"
	"testing"
	"time"
)

func TestHashingWaitsForASlotAndThenGivesUp(t *testing.T) {
	for i := 0; i < maxConcurrentHashes; i++ {
		hashSlots <- struct{}{}
	}
	cheap := Argon2idParams{Memory: 8, Iterations: 1, Parallelism: 1, KeyLength: 16}
	if _, err := deriveKey("password", []byte("saltsalt"), cheap, 10*time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	for i := 0; i < maxConcurrentHashes; i++ {
		<-hashSlots
	}
	if _, err := deriveKey("password", []byte("saltsalt"), cheap, time.Second); err != nil {
		t.Fatalf("a free slot was not used: %v", err)
	}
	if len(hashSlots) != 0 {
		t.Fatal("the slot was not given back")
	}
}
