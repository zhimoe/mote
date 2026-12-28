package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"crypto/pbkdf2"
)

const sessionCookieName = "mote_gateway_session"

const passwordIterations = 100_000

type authContextKey struct{}

type principal struct {
	User      User
	TokenHash string
	ViaCookie bool
}

func currentPrincipal(r *http.Request) principal {
	p, _ := r.Context().Value(authContextKey{}).(principal)
	return p
}

func validateEmail(email string) bool {
	email = strings.TrimSpace(email)
	if email == "" || len(email) > 254 || !strings.Contains(email, "@") {
		return false
	}
	addr, err := mail.ParseAddress(email)
	return err == nil && strings.EqualFold(addr.Address, email)
}

func validatePassword(password string) error {
	if len(password) < 8 || len(password) > 1024 {
		return errors.New("password must be between 8 and 1024 characters")
	}
	return nil
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, passwordIterations, 32)
	if err != nil {
		return "", err
	}
	return "pbkdf2-sha256$" + strconv.Itoa(passwordIterations) + "$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(key), nil
}

func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1000 || iterations > 10_000_000 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(key, expected) == 1
}

var dummyPasswordHash = func() string {
	h, err := hashPassword("mote-dummy-timing-guard-password")
	if err != nil {
		panic(err)
	}
	return h
}()

func (s *Server) cookieSecure(r *http.Request) bool {
	if s.cfg.SecureCookies {
		return true
	}
	if r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		return true
	}
	return false
}

func (s *Server) issueToken(ctx context.Context, w http.ResponseWriter, r *http.Request, user User) (string, error) {
	raw := rand.Text()
	expires := s.now().Add(s.cfg.SessionTTL)
	if err := s.store.SaveAuthToken(ctx, hashToken(raw), user.ID, expires); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    raw,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.cookieSecure(r),
		SameSite: http.SameSiteStrictMode,
	})
	return raw, nil
}

func (s *Server) clearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cookieSecure(r), SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) authenticate(r *http.Request) (principal, error) {
	var raw string
	viaCookie := false
	if header := r.Header.Get("Authorization"); header != "" {
		token, ok := strings.CutPrefix(header, "Bearer ")
		if !ok || strings.TrimSpace(token) == "" {
			return principal{}, errors.New("invalid authorization header")
		}
		raw = strings.TrimSpace(token)
	} else if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		raw = cookie.Value
		viaCookie = true
	} else {
		return principal{}, errors.New("authentication required")
	}
	hash := hashToken(raw)
	user, err := s.store.TokenUser(r.Context(), hash, s.now())
	if err != nil {
		return principal{}, err
	}
	if viaCookie && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
			return principal{}, errors.New("cross-origin cookie request rejected")
		}
		if rawOrigin := strings.TrimSpace(r.Header.Get("Origin")); rawOrigin != "" {
			origin, err := url.Parse(rawOrigin)
			if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || !strings.EqualFold(origin.Host, r.Host) {
				return principal{}, errors.New("cross-origin cookie request rejected")
			}
		} else if rawRef := strings.TrimSpace(r.Header.Get("Referer")); rawRef != "" {
			ref, err := url.Parse(rawRef)
			if err != nil || (ref.Scheme != "http" && ref.Scheme != "https") || !strings.EqualFold(ref.Host, r.Host) {
				return principal{}, errors.New("cross-origin cookie request rejected")
			}
		}
		if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil {
				return principal{}, errors.New("cross-origin cookie request rejected")
			}
			switch mediaType {
			case "text/plain", "application/x-www-form-urlencoded", "multipart/form-data":
				return principal{}, errors.New("cross-origin cookie request rejected")
			}
		}
	}
	return principal{User: user, TokenHash: hash, ViaCookie: viaCookie}, nil
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), authContextKey{}, p)))
	}
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DisableRegistration {
		writeError(w, http.StatusForbidden, "registration_disabled", "self-registration is disabled")
		return
	}
	var body struct {
		Email      string `json:"email"`
		Password   string `json:"password"`
		Name       string `json:"name"`
		TenantName string `json:"tenant_name"`
	}
	if err := decodeJSONBody(w, r, 64<<10, &body); err != nil {
		writeError(w, err.Status, err.Code, err.Message)
		return
	}
	if !validateEmail(body.Email) {
		writeError(w, http.StatusBadRequest, "invalid_email", "a valid email address is required")
		return
	}
	if err := validatePassword(body.Password); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_password", err.Error())
		return
	}
	hash, err := hashPassword(body.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not hash password")
		return
	}
	user, tenant, role, err := s.store.CreateAccount(r.Context(), body.Email, body.Name, hash, body.TenantName)
	if errors.Is(err, ErrConflict) {
		writeError(w, http.StatusConflict, "email_exists", "an account with this email already exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not create account")
		return
	}
	token, err := s.issueToken(r.Context(), w, r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not create session token")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"token": token, "user": user,
		"memberships": []Membership{{UserID: user.ID, TenantID: tenant.ID, Role: role, TenantName: tenant.Name}},
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decodeJSONBody(w, r, 64<<10, &body); err != nil {
		writeError(w, err.Status, err.Code, err.Message)
		return
	}
	user, hash, err := s.store.UserAuth(r.Context(), body.Email)
	if errors.Is(err, ErrNotFound) {
		_ = verifyPassword(body.Password, dummyPasswordHash)
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load account")
		return
	}
	if !verifyPassword(body.Password, hash) {
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}
	token, err := s.issueToken(r.Context(), w, r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not create session token")
		return
	}
	memberships, err := s.store.ListMemberships(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load memberships")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": user, "memberships": memberships})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	p := currentPrincipal(r)
	if err := s.store.DeleteAuthToken(r.Context(), p.TokenHash); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not revoke token")
		return
	}
	s.clearCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p := currentPrincipal(r)
	memberships, err := s.store.ListMemberships(r.Context(), p.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not load memberships")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": p.User, "memberships": memberships})
}

func (s *Server) requireTenant(r *http.Request, tenantID string, minRole Role) (Role, *APIError) {
	p := currentPrincipal(r)
	role, err := s.store.GetMembership(r.Context(), p.User.ID, tenantID)
	if errors.Is(err, ErrNotFound) {
		return "", apiErr(http.StatusForbidden, "forbidden", "not a member of this tenant")
	}
	if err != nil {
		return "", apiErr(http.StatusInternalServerError, "internal_error", "could not check membership")
	}
	if role.Rank() < minRole.Rank() {
		return "", apiErr(http.StatusForbidden, "forbidden", "insufficient role for this action")
	}
	return role, nil
}

func (s *Server) handleCreateMember(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("tid")
	callerRole, apiE := s.requireTenant(r, tid, RoleAdmin)
	if apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
		Role     Role   `json:"role"`
	}
	if err := decodeJSONBody(w, r, 64<<10, &body); err != nil {
		writeError(w, err.Status, err.Code, err.Message)
		return
	}
	if body.Role == "" {
		body.Role = RoleMember
	}
	if !body.Role.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_role", "role must be owner, admin, member, or viewer")
		return
	}
	if body.Role == RoleOwner && callerRole != RoleOwner {
		writeError(w, http.StatusForbidden, "forbidden", "only an owner can add another owner")
		return
	}
	if !validateEmail(body.Email) {
		writeError(w, http.StatusBadRequest, "invalid_email", "a valid email address is required")
		return
	}
	if err := validatePassword(body.Password); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_password", err.Error())
		return
	}
	hash, err := hashPassword(body.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not hash password")
		return
	}
	user, err := s.store.CreateMember(r.Context(), tid, body.Email, body.Name, hash, body.Role)
	if errors.Is(err, ErrConflict) {
		writeError(w, http.StatusConflict, "email_exists", "an account with this email already exists")
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "tenant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not create member")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": user, "role": body.Role})
}

func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("tid")
	if _, apiE := s.requireTenant(r, tid, RoleAdmin); apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	members, err := s.store.ListMembers(r.Context(), tid)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not list members")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

func (s *Server) handleListTenantWorkspaces(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("tid")
	if _, apiE := s.requireTenant(r, tid, RoleViewer); apiE != nil {
		writeError(w, apiE.Status, apiE.Code, apiE.Message)
		return
	}
	workspaces, err := s.store.ListWorkspaces(r.Context(), tid)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "could not list workspaces")
		return
	}
	views := make([]WorkspaceView, 0, len(workspaces))
	for _, ws := range workspaces {
		views = append(views, ws.View())
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": views})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, limit int64, v any) *APIError {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return apiErr(http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
		}
		return apiErr(http.StatusBadRequest, "invalid_request", "could not read request body")
	}
	if err := unmarshalJSON(data, v); err != nil {
		return apiErr(http.StatusBadRequest, "invalid_json", "invalid JSON body")
	}
	return nil
}
