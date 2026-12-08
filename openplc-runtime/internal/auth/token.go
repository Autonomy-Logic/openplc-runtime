// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// TokenLifetime is sessions.TOKEN_LIFETIME, the JWT_ACCESS_TOKEN_EXPIRES of restapi.py.
const TokenLifetime = 15 * time.Minute

// Claims is the payload flask_jwt_extended writes, plus the session claims of sessions.py.
type Claims struct {
	Fresh   bool   `json:"fresh"`
	IAT     int64  `json:"iat"`
	JTI     string `json:"jti"`
	Type    string `json:"type"`
	Sub     string `json:"sub"`
	NBF     int64  `json:"nbf"`
	CSRF    string `json:"csrf"`
	Exp     int64  `json:"exp"`
	SID     string `json:"sid"`
	IssuedM int64  `json:"iat_ms"`

	// hasJTI, hasSID: the claim is a string; issuedInt: iat_ms is a JSON integer.
	hasJTI, hasSID, issuedInt bool
	// exp is the exp claim when it is a number, for sessions._expiry.
	exp    float64
	hasExp bool
}

// HasSession reports whether the token carries string sid and jti claims, as check_token requires.
func (c *Claims) HasSession() bool { return c.hasSID && c.hasJTI }

// Refusal is a token that is not in force, with the reply flask_jwt_extended gives for it.
type Refusal struct {
	Status  int
	Message string
}

func (r *Refusal) Error() string { return r.Message }

func invalid(message string) *Refusal { return &Refusal{422, message} }

var (
	refusedExpired = &Refusal{401, "Token has expired"}
	refusedRevoked = &Refusal{401, "Token has been revoked"}
)

// IsExpired reports whether err is the refusal of an expired token.
func IsExpired(err error) bool {
	refusal, ok := err.(*Refusal)
	return ok && refusal == refusedExpired
}

// IssueToken is create_access_token(identity=user, additional_claims={sid, iat_ms}).
func (s *Store) IssueToken(userID int64, sid string, issuedMilli int64) (string, error) {
	now := s.now()
	jti, err := uuid4()
	if err != nil {
		return "", err
	}
	csrf, err := uuid4()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(Claims{
		IAT: now.Unix(), JTI: jti, Type: "access", Sub: strconv.FormatInt(userID, 10), NBF: now.Unix(),
		CSRF: csrf, Exp: now.Add(TokenLifetime).Unix(), SID: sid, IssuedM: issuedMilli,
	})
	if err != nil {
		return "", err
	}
	input := segment([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + segment(payload)
	return input + "." + segment(s.mac(input)), nil
}

func uuid4() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func segment(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func (s *Store) mac(input string) []byte {
	mac := hmac.New(sha256.New, []byte(s.Secrets.JWTSecret))
	mac.Write([]byte(input))
	return mac.Sum(nil)
}

// decodeSegment is PyJWT's _decode_base64url_segment: up to two '=' and canonical base64url only.
func decodeSegment(raw, name string) ([]byte, error) {
	stripped := strings.TrimRight(raw, "=")
	padding := len(raw) - len(stripped)
	if padding > 2 || (padding > 0 && len(raw)%4 != 0) || len(stripped)%4 == 1 {
		return nil, invalid("Invalid " + name + " padding")
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(stripped)
	if err != nil {
		return nil, invalid("Invalid " + name + " padding")
	}
	return decoded, nil
}

// DecodeToken is flask_jwt_extended.decode_token: signature, algorithm and claim checks of PyJWT,
// with exp skipped when allowExpired. It does not check the token type or revocation.
func (s *Store) DecodeToken(token string, allowExpired bool) (*Claims, error) {
	signingInput, cryptoSegment, ok := cutLast(token, ".")
	if !ok {
		return nil, invalid("Not enough segments")
	}
	headerSegment, payloadSegment, ok := strings.Cut(signingInput, ".")
	if !ok {
		return nil, invalid("Not enough segments")
	}
	headerRaw, err := decodeSegment(headerSegment, "header")
	if err != nil {
		return nil, err
	}
	header, err := jsonObject(headerRaw, "header")
	if err != nil {
		return nil, err
	}
	payloadRaw, err := decodeSegment(payloadSegment, "payload")
	if err != nil {
		return nil, err
	}
	signature, err := decodeSegment(cryptoSegment, "crypto")
	if err != nil {
		return nil, err
	}
	alg, present := header["alg"]
	if !present {
		return nil, invalid("Algorithm not specified")
	}
	if name, isString := alg.(string); !isString || name != "HS256" {
		return nil, invalid("The specified alg value is not allowed")
	}
	if !hmac.Equal(s.mac(signingInput), signature) {
		return nil, invalid("Signature verification failed")
	}
	payload, err := jsonObject(payloadRaw, "payload")
	if err != nil {
		return nil, err
	}
	return s.validateClaims(payload, allowExpired)
}

func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

func jsonObject(raw []byte, name string) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, invalid("Invalid " + name + " string: " + err.Error())
	}
	if decoder.More() {
		return nil, invalid("Invalid " + name + " string: extra data")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, invalid("Invalid " + name + " string: must be a json object")
	}
	return object, nil
}

// pyInt is Python's int() on a decoded JSON value.
func pyInt(value any) (int64, bool) {
	switch v := value.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
		f, err := v.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, false
		}
		return int64(f), true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func isJSONInteger(value any) bool {
	n, ok := value.(json.Number)
	return ok && !strings.ContainsAny(string(n), ".eE")
}

func (s *Store) validateClaims(payload map[string]any, allowExpired bool) (*Claims, error) {
	now := s.NowSeconds()
	if raw, ok := payload["iat"]; ok {
		iat, valid := pyInt(raw)
		if !valid {
			return nil, invalid("Issued At claim (iat) must be an integer.")
		}
		if float64(iat) > now {
			return nil, invalid("The token is not yet valid (iat)")
		}
	}
	if raw, ok := payload["nbf"]; ok {
		nbf, valid := pyInt(raw)
		if !valid {
			return nil, invalid("Not Before claim (nbf) must be an integer.")
		}
		if float64(nbf) > now {
			return nil, invalid("The token is not yet valid (nbf)")
		}
	}
	if raw, ok := payload["exp"]; ok && !allowExpired {
		exp, valid := pyInt(raw)
		if !valid {
			return nil, invalid("Expiration Time claim (exp) must be an integer.")
		}
		if float64(exp) <= now {
			return nil, refusedExpired
		}
	}
	if raw, ok := payload["sub"]; ok {
		if _, isString := raw.(string); !isString {
			return nil, invalid("Subject must be a string")
		}
	}
	if raw, ok := payload["jti"]; ok {
		if _, isString := raw.(string); !isString {
			return nil, invalid("JWT ID must be a string")
		}
	}
	if _, ok := payload["sub"]; !ok {
		return nil, invalid("Missing claim: sub")
	}
	return claimsOf(payload), nil
}

func claimsOf(payload map[string]any) *Claims {
	c := &Claims{Type: "access"}
	c.Sub, _ = payload["sub"].(string)
	c.JTI, c.hasJTI = payload["jti"].(string)
	c.SID, c.hasSID = payload["sid"].(string)
	c.CSRF, _ = payload["csrf"].(string)
	c.Fresh, _ = payload["fresh"].(bool)
	if raw, ok := payload["type"]; ok {
		c.Type, _ = raw.(string)
	}
	c.IAT, _ = pyInt(payload["iat"])
	c.NBF, _ = pyInt(payload["nbf"])
	if n, ok := payload["exp"].(json.Number); ok {
		if f, err := n.Float64(); err == nil {
			c.exp, c.hasExp = f, true
			c.Exp = int64(f)
		}
	}
	if raw, ok := payload["iat_ms"]; ok && isJSONInteger(raw) {
		c.IssuedM, c.issuedInt = pyInt(raw)
	}
	return c
}

// ParseToken is decode_token with flask_jwt_extended's token type check; no revocation check.
func (s *Store) ParseToken(token string) (*Claims, error) {
	c, err := s.DecodeToken(token, false)
	if err != nil {
		return nil, err
	}
	if c.Type == "refresh" {
		return nil, invalid("Only non-refresh tokens are allowed")
	}
	return c, nil
}

// Verify is verify_jwt_in_request: decoding, the type check, restapi.check_if_token_revoked and
// the user lookup. A token that is not in force gives a *Refusal.
func (s *Store) Verify(ctx context.Context, token string) (*User, *Claims, error) {
	c, err := s.ParseToken(token)
	if err != nil {
		return nil, nil, err
	}
	revoked, err := s.TokenRevoked(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	if revoked {
		return nil, nil, refusedRevoked
	}
	u, err := s.UserBySubject(ctx, c.Sub)
	if err != nil {
		return nil, nil, err
	}
	if u == nil {
		return nil, nil, &Refusal{401, "Error loading the user " + c.Sub}
	}
	return u, c, nil
}

// TokenRevoked is restapi.check_if_token_revoked: true when the token is rotated, signed out, or
// its session or account ended. A reused rotated token past the grace ends its session.
func (s *Store) TokenRevoked(ctx context.Context, c *Claims) (bool, error) {
	u, err := s.UserByID(ctx, subjectID(c.Sub))
	if err != nil {
		return false, err
	}
	if u == nil {
		return true, nil
	}
	refusal, err := s.CheckToken(ctx, c, u.ValidAfterMilli)
	if err != nil {
		return false, err
	}
	if refusal == nil {
		return false, nil
	}
	if refusal.Log {
		s.logger().Warn(fmt.Sprintf("Refused a token of account %s: %s", u.Username, refusal.Reason))
	}
	return true, nil
}

// subjectID is restapi._subject_id.
func subjectID(sub string) int64 {
	id, err := strconv.ParseInt(strings.TrimSpace(sub), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// ParseAuthorization is flask_jwt_extended's Authorization header parsing. missing marks the
// NoAuthorizationError cases, which optional verification treats as no token; refusal is the reply.
func ParseAuthorization(header string) (token string, missing bool, refusal *Refusal) {
	header = strings.Trim(strings.TrimSpace(header), ",")
	if header == "" {
		return "", true, &Refusal{401, "Missing Authorization Header"}
	}
	var bearer []string
	for _, field := range splitCommaFields(header) {
		if parts := strings.Fields(field); len(parts) > 0 && parts[0] == "Bearer" {
			bearer = append(bearer, field)
		}
	}
	if len(bearer) != 1 {
		return "", true, &Refusal{401, "Missing 'Bearer' type in 'Authorization' header. Expected 'Authorization: Bearer <JWT>'"}
	}
	parts := strings.Fields(bearer[0])
	if len(parts) != 2 {
		return "", false, invalid("Bad Authorization header. Expected 'Authorization: Bearer <JWT>'")
	}
	return parts[1], false, nil
}

// splitCommaFields is re.split(r",\s*", value).
func splitCommaFields(value string) []string {
	var fields []string
	for {
		i := strings.IndexByte(value, ',')
		if i < 0 {
			return append(fields, value)
		}
		fields = append(fields, value[:i])
		value = strings.TrimLeft(value[i+1:], " \t\n\r\f\v")
	}
}
