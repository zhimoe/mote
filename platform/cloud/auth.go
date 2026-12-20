package cloud

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
)

const (
	sessionCookieName  = "mote_cloud_session"
	passwordIterations = 100_000
)

type authContextKey struct{}

type principal struct {
	User      User
	TokenHash string
	ViaCookie bool
}

func currentUser(r *http.Request) User {
	p, _ := r.Context().Value(authContextKey{}).(principal)
	return p.User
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
	if len(password) < 8 || len(password) > 128 {
		return errors.New("password must be between 8 and 128 characters")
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

func (s *Server) issueToken(ctx context.Context, w http.ResponseWriter, user User) (string, error) {
	raw := newToken()
	expires := s.now().Add(s.cfg.SessionTTL)
	if err := s.store.SaveAuthToken(ctx, hashToken(raw), user.ID, expires); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: raw, Path: "/", Expires: expires,
		MaxAge: int(s.cfg.SessionTTL.Seconds()), HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteStrictMode,
	})
	return raw, nil
}

func (s *Server) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteStrictMode,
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
		if origin := r.Header.Get("Origin"); origin != "" {
			parsed, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(parsed.Host, r.Host) {
				return principal{}, errors.New("cross-origin cookie request rejected")
			}
		}
	}
	return principal{User: user, TokenHash: hash, ViaCookie: viaCookie}, nil
}

// requireAuth wraps a handler with opaque-token authentication (Bearer or HttpOnly cookie).
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "请先登录")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), authContextKey{}, p)))
	}
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DisableSignup {
		writeError(w, http.StatusForbidden, "signup_disabled", "当前站点已关闭注册")
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if !decodeJSON(w, r, 64<<10, &body) {
		return
	}
	body.Email = strings.ToLower(strings.TrimSpace(body.Email))
	body.Name = strings.TrimSpace(body.Name)
	if len(body.Name) > 80 {
		writeError(w, http.StatusBadRequest, "invalid_name", "昵称不能超过 80 个字符")
		return
	}
	if !validateEmail(body.Email) {
		writeError(w, http.StatusBadRequest, "invalid_email", "请输入有效的邮箱地址")
		return
	}
	if err := validatePassword(body.Password); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_password", err.Error())
		return
	}
	hash, err := hashPassword(body.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法处理密码")
		return
	}
	user, err := s.store.CreateUser(r.Context(), body.Email, body.Name, hash)
	if errors.Is(err, ErrConflict) {
		writeError(w, http.StatusConflict, "email_exists", "该邮箱已注册")
		return
	}
	if err != nil {
		s.logger.Error("create user", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "注册失败，请稍后重试")
		return
	}
	token, err := s.issueToken(r.Context(), w, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法创建登录会话")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": token, "user": user})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, 64<<10, &body) {
		return
	}
	user, hash, err := s.store.UserAuth(r.Context(), body.Email)
	if errors.Is(err, ErrNotFound) || (err == nil && !verifyPassword(body.Password, hash)) {
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "邮箱或密码不正确")
		return
	}
	if err != nil {
		s.logger.Error("load user auth", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "登录失败，请稍后重试")
		return
	}
	token, err := s.issueToken(r.Context(), w, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "无法创建登录会话")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": user})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	p := currentPrincipal(r)
	if err := s.store.DeleteAuthToken(r.Context(), p.TokenHash); err != nil {
		s.logger.Warn("revoke auth token", "error", err)
	}
	s.clearCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	usage, err := s.store.UserUsage(r.Context(), user.ID)
	if err != nil {
		s.logger.Warn("user usage", "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "usage": usage, "instance": s.cfg.InstanceID})
}
