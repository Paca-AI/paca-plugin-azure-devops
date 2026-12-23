package main

import (
	"errors"
	"time"
)

// store is what the provider needs persisted. The production implementation
// (dbStore) is backed by the plugin's tables; tests use an in-memory one.
// Secrets are decrypted by the store, never by callers.
type store interface {
	loadIdentity(id string) (identityRecord, error)
	createIdentity(r identityRecord) (id string, err error)
	deleteIdentity(id string) error
	saveSetup(s setupSession) error
	loadSetup(state string) (setupSession, error)
	// claimSetup marks the setup as completed and reports whether this call was
	// the one that did.
	claimSetup(state string) (bool, error)
}

var errNoSuchIdentity = errors.New("azure devops identity not found")
var errNoSuchSetup = errors.New("setup session not found")
var errUndecryptable = errors.New("azure devops identity secret cannot be decrypted")

// identityRecord is one personal-access-token identity.
type identityRecord struct {
	ID            string // row id; the SPI IdentityRef.ID
	Host          string
	Org           string // the organization the token was connected for
	UserID        string // the token owner's identity id (a GUID)
	Account       string // the token owner's sign-in name
	Name          string
	Token         string
	ReadToken     string
	WebhookSecret string
	ExpiresAt     time.Time // as the user entered it; zero when unknown
}

type setupSession struct {
	State     string
	Scope     string
	AgentID   string
	Host      string
	Completed bool
	ExpiresAt time.Time
}

func (r identityRecord) api() *adoAPI { return &adoAPI{org: r.Org, token: r.Token} }
