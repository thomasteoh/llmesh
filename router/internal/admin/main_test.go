package admin

import (
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

const productionBcryptCost = 12

func TestMain(m *testing.M) {
	if bcryptCost != productionBcryptCost {
		panic("the password hash cost has changed")
	}
	// A sign-in at full cost takes seconds under the race detector. Besides the
	// wait, rate limits refilled between the attempts meant to use them up.
	bcryptCost = bcrypt.MinCost
	dummyHash = newDummyHash()
	os.Exit(m.Run())
}
