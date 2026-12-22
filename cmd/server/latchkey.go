package main

import (
	"cmp"
	"os"

	access "github.com/galaxy-io/modules/latchkey"

	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/version"
)

// latchkeyFromEnv connects the server to Latchkey per LATCHKEY_MODE,
// LATCHKEY_ADDR and LATCHKEY_TOKEN_FILE. Filament does not embed Latchkey,
// so embedded mode is refused.
func latchkeyFromEnv() (*access.Access, error) {
	reg, err := server.NewLatchkeyRegistration(access.RegistrationVersion(version.Version))
	if err != nil {
		return nil, err
	}
	return access.FromEnv(reg, latchkeyEnv, os.Getenv("AUTH_PROVIDER") != "")
}

// latchkeyEnv reads the environment with LATCHKEY_MODE defaulting to off, so
// an identity provider with no Latchkey keeps today's behavior.
func latchkeyEnv(key string) string {
	if key == "LATCHKEY_MODE" {
		return cmp.Or(os.Getenv(key), "off")
	}
	return os.Getenv(key)
}
