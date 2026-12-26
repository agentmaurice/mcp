// Command e2eseed puts one test credential in the sealed store of a held
// session, for the end-to-end replays of AGENT-2146. It is not shipped in the
// image: nothing in the product provisions a credential this way (the vault
// provider is a later one). The password comes from the environment, never
// from the command line.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
)

func main() {
	dir := flag.String("dir", "", "sealed store directory")
	keyFile := flag.String("key-file", "", "state key file")
	person := flag.String("person", "", "person reference")
	entity := flag.String("entity", "", "entity reference")
	ref := flag.String("credential-ref", "", "opaque credential reference")
	user := flag.String("username", "", "username")
	origin := flag.String("origin", "", "origin the credential may be typed on")
	flag.Parse()
	password := os.Getenv("E2E_SEED_PASSWORD")
	store, err := profile.NewSealedStoreFromKeyFile(*dir, *keyFile)
	if err != nil {
		fail(err)
	}
	owner, err := profile.Ref(*person, *entity)
	if err != nil {
		fail(err)
	}
	if err := store.PutCredentials(*ref, profile.Credentials{Username: *user, Password: password, Origin: *origin, Owner: owner}); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "e2eseed:", err)
	os.Exit(1)
}
