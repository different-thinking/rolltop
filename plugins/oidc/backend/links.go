// File overview: Which Rolltop user an account at the identity provider belongs to.

package main

import (
	"context"
	"errors"
	"time"

	"rolltop/backend/store"
)

// errOIDCUserNotCreated marks a user the store did not take, which is where two
// sign-ins that create the same one meet.
var errOIDCUserNotCreated = errors.New("OIDC user was not created")

// refusedError is an answer for the person signing in, not a failure.
type refusedError string

func (e refusedError) Error() string { return string(e) }

// resolveOIDCUser finds the user behind an account at the provider.
//
// The subject decides once an account has signed in: it is the only claim that
// names one account for good, while an address can be changed or handed to the
// next person. The address therefore introduces the two to each other exactly
// once. After that a different account carrying the same address is refused,
// not let in.
func resolveOIDCUser(ctx context.Context, st *store.Store, cfg oidcConfig, subject, email, name string) (store.User, error) {
	user, err := linkedOIDCUser(ctx, st, cfg, subject)
	if !store.IsNotFound(err) {
		return user, err
	}
	user, err = st.GetUserByEmail(ctx, email)
	if store.IsNotFound(err) {
		admin, refused := cfg.mayCreate(ctx, st, email)
		if refused != nil {
			return store.User{}, refused
		}
		user, err = createOIDCUser(ctx, st, email, firstNonEmpty(name, email), admin)
		if errors.Is(err, errOIDCUserNotCreated) {
			// The same sign-in from a second tab may have been faster.
			if existing, lookupErr := st.GetUserByEmail(ctx, email); lookupErr == nil {
				user, err = existing, nil
			}
		}
	}
	if err != nil {
		return store.User{}, err
	}
	linked, err := st.DB().ExecContext(ctx, `INSERT INTO plugin_oidc_links (user_id, issuer, subject, created_at)
		VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, user.ID, cfg.Issuer, subject, time.Now().Unix())
	if err != nil {
		return store.User{}, err
	}
	if n, err := linked.RowsAffected(); err != nil {
		return store.User{}, err
	} else if n > 0 {
		return user, nil
	}
	// Something is linked already: this very account, by a sign-in that ran
	// beside this one, or another one.
	user, err = linkedOIDCUser(ctx, st, cfg, subject)
	if store.IsNotFound(err) {
		return store.User{}, refusedError("This Rolltop user is already connected to a different account at the sign-in provider. Ask your administrator.")
	}
	return user, err
}

// linkedOIDCUser returns the user an account at the provider is connected to,
// or an error store.IsNotFound knows.
func linkedOIDCUser(ctx context.Context, st *store.Store, cfg oidcConfig, subject string) (store.User, error) {
	var userID int64
	err := st.DB().QueryRowContext(ctx, `SELECT user_id FROM plugin_oidc_links WHERE issuer = ? AND subject = ?`, cfg.Issuer, subject).Scan(&userID)
	if err != nil {
		return store.User{}, err
	}
	return st.GetUserByID(ctx, userID)
}

// mayCreate decides whether an address nobody here has yet gets a user, and
// whether that user is the administrator. Without a list of who is meant,
// everybody with an account at the provider would get one. The first user of an
// installation runs it, so that one has to be named by address: a domain says
// who may come in, not who is in charge.
func (c oidcConfig) mayCreate(ctx context.Context, st *store.Store, email string) (admin bool, err error) {
	if !c.AutoCreate || len(c.AllowedEmails) == 0 && len(c.AllowedDomains) == 0 {
		return false, refusedError("No Rolltop user exists for this OIDC account.")
	}
	count, err := st.CountUsers(ctx)
	if err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}
	if !c.AllowedEmails[email] {
		return false, refusedError("This installation has no administrator yet. Create one on the start page first.")
	}
	return true, nil
}
