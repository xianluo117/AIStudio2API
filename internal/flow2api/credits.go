package flow2api

import (
	"context"
	"errors"
	"net/http"
	"time"
)

func (c *Client) adminLogin(ctx context.Context) (string, error) {
	var login struct {
		Success bool   `json:"success"`
		Token   string `json:"token"`
	}
	if err := c.json(ctx, http.MethodPost, "/api/admin/login", "admin login", "", map[string]string{"username": c.adminUsername, "password": c.adminPassword}, &login, adminBodyLimit); err != nil {
		return "", err
	}
	if !login.Success || !validSecret(login.Token) || login.Token == c.businessKey {
		return "", errors.New("invalid Flow2API admin login response")
	}
	return login.Token, nil
}

func (c *Client) adminLogout(ctx context.Context, token string) {
	logout, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	_ = c.json(logout, http.MethodPost, "/api/admin/logout", "admin logout", token, nil, nil, adminBodyLimit)
}

// CheckCredits requires the sidecar's identity-bound, read-only balance endpoint.
// ID zero is only used to migrate a previously connected record without an ID.
func (c *Client) CheckCredits(ctx context.Context, id int64, email string) (Account, error) {
	email = normalizeEmail(email)
	if email == "" || id < 0 {
		return Account{}, ErrIdentityMismatch
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	token, err := c.adminLogin(ctx)
	if err != nil {
		return Account{}, err
	}
	defer c.adminLogout(ctx, token)
	input := struct {
		ID            int64  `json:"id,omitempty"`
		ExpectedEmail string `json:"expected_email"`
	}{id, email}
	var result struct {
		Success bool    `json:"success"`
		Token   Account `json:"token"`
	}
	if err = c.json(ctx, http.MethodPost, "/api/tokens/credits-verified", "verified credits check", token, input, &result, adminBodyLimit); err != nil {
		return Account{}, err
	}
	account := result.Token
	if !result.Success || account.ID <= 0 || (id > 0 && id != account.ID) || normalizeEmail(account.Email) != email {
		return Account{}, ErrIdentityMismatch
	}
	if account.Credits == nil || *account.Credits < 0 {
		return Account{}, errors.New("Flow2API did not return a valid balance")
	}
	account.Email = email
	return account, nil
}
