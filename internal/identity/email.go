package identity

import (
	"context"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
)

type emailRepository interface {
	SetAccountEmail(context.Context, string, string, uint64) error
	ForgotPassword(context.Context, string, string) (bool, error)
	CheckResetCode(context.Context, string, string) error
	ConsumeMailCode(context.Context, string, string, string, string) (string, error)
}
type managedEmailRepository interface {
	SetManagedAccountEmail(context.Context, string, string, string, domain.Principal) (domain.User, error)
}

type EmailProfile struct {
	Email    string `json:"email"`
	Verified bool   `json:"verified"`
}

func (s *AccessService) EmailProfile(ctx context.Context, p domain.Principal) (EmailProfile, error) {
	if p.UserID == "" || s.accounts == nil {
		return EmailProfile{}, ErrForbidden
	}
	u, _, err := s.accounts.GetUser(ctx, p.UserID)
	return EmailProfile{u.Email, u.EmailVerified}, err
}
func (s *AccessService) SetEmail(ctx context.Context, p domain.Principal, email, password string) error {
	repo, ok := s.accounts.(emailRepository)
	if !ok || p.UserID == "" || p.AuthMethod != "local_password" {
		return ErrForbidden
	}
	addr, err := domain.Mailbox(email)
	if err != nil {
		return ErrInvalid
	}
	if err := s.VerifyAccountPassword(ctx, p.UserID, password); err != nil {
		return err
	}
	return repo.SetAccountEmail(ctx, p.UserID, addr, p.CredentialGeneration)
}

// SetManagedEmail updates the account currently displayed by an administrator.
// Only the owner can prove control of the replacement address.
func (s *AccessService) SetManagedEmail(ctx context.Context, actor domain.Principal, id, expectedEmail, email string) (domain.User, error) {
	if actor.Role != "admin" || actor.Subject == "" {
		return domain.User{}, ErrForbidden
	}
	addr, err := domain.Mailbox(email)
	if err != nil || id == "" {
		return domain.User{}, ErrInvalid
	}
	repo, ok := s.accounts.(managedEmailRepository)
	if !ok {
		return domain.User{}, ErrInvalid
	}
	return repo.SetManagedAccountEmail(ctx, id, expectedEmail, addr, actor)
}

func (s *AccessService) RequestReset(ctx context.Context, username, email string) error {
	repo, ok := s.accounts.(emailRepository)
	if !ok {
		return nil
	}
	addr, err := domain.Mailbox(email)
	if err != nil || addr == "" || !validUsername(strings.ToLower(strings.TrimSpace(username))) {
		return nil
	}
	_, err = repo.ForgotPassword(ctx, username, addr)
	return err
}
func (s *AccessService) ConfirmEmail(ctx context.Context, username, code string) error {
	repo, ok := s.accounts.(emailRepository)
	if !ok || len(code) != 32 {
		return ErrInvalid
	}
	_, err := repo.ConsumeMailCode(ctx, domain.MailVerify, username, code, "")
	return err
}
func (s *AccessService) ResetPassword(ctx context.Context, username, code, password string) (string, error) {
	repo, ok := s.accounts.(emailRepository)
	if !ok || len(code) != 32 {
		return "", ErrInvalid
	}
	if err := repo.CheckResetCode(ctx, username, code); err != nil {
		return "", err
	}
	select {
	case s.passwordSlots <- struct{}{}:
		defer func() { <-s.passwordSlots }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	hash, err := hashPassword(password)
	if err != nil {
		return "", err
	}
	id, err := repo.ConsumeMailCode(ctx, domain.MailReset, username, code, hash)
	if err == nil {
		s.clearLoginFailures(strings.ToLower(strings.TrimSpace(username)))
	}
	return id, err
}
