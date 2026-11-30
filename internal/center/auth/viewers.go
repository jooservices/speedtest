package auth

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrEmailTaken means an account with that e-mail address exists, whatever its role.
	ErrEmailTaken = errors.New("e-mail address is already in use")
	// ErrInvalidEmail means the e-mail address is not a single plain mailbox.
	ErrInvalidEmail = errors.New("e-mail address is not valid")
)

// Viewer is a read-only account as the owner sees it. It never carries a password hash.
type Viewer struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"createdAt"`
}

// ViewerStore persists viewer accounts. Removing a viewer also ends all of that viewer's sessions.
type ViewerStore interface {
	CreateViewer(ctx context.Context, email, passwordHash string) (Viewer, error)
	ListViewers(ctx context.Context, limit, offset int) ([]Viewer, int, error)
	DeleteViewer(ctx context.Context, id string) error
}

// ViewerService lets the owner create, list and remove viewer accounts.
type ViewerService struct {
	store ViewerStore
}

// NewViewerService returns a service over store.
func NewViewerService(store ViewerStore) (*ViewerService, error) {
	if store == nil {
		return nil, errors.New("viewer store is required")
	}
	return &ViewerService{store: store}, nil
}

// Create adds a viewer with an initial password. The e-mail is normalised like at sign-in; ErrInvalidEmail,
// ErrPasswordPolicy and ErrEmailTaken describe what the caller must fix.
func (s *ViewerService) Create(ctx context.Context, email, password string) (Viewer, error) {
	normalized := normalizeEmail(email)
	if !validEmail(normalized) {
		return Viewer{}, ErrInvalidEmail
	}
	hash, err := HashPassword(password)
	if err != nil {
		return Viewer{}, err
	}
	return s.store.CreateViewer(ctx, normalized, hash)
}

// List returns one page of viewers, oldest first, and the total.
func (s *ViewerService) List(ctx context.Context, page, size int) ([]Viewer, int, error) {
	return s.store.ListViewers(ctx, size, (page-1)*size)
}

// Remove deletes a viewer and, with it, every session of that viewer; ErrNotFound means there is no such viewer.
func (s *ViewerService) Remove(ctx context.Context, id string) error {
	return s.store.DeleteViewer(ctx, id)
}
