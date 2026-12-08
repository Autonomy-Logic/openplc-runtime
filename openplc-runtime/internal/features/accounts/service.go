// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// Service holds the account use cases of restapi.py.
type Service struct {
	Store  *auth.Store
	Logger *slog.Logger
}

func userDict(u *auth.User) map[string]any {
	return map[string]any{"id": u.ID, "username": u.Username, "role": u.Role}
}

// invalidRoleMessage is access.invalid_role_message.
func invalidRoleMessage(role any) string {
	if role == auth.RoleLegacyUser {
		return "The role 'user' is now 'engineer'. Use one of: " + strings.Join(auth.Roles, ", ")
	}
	return "Invalid role. Must be one of: " + strings.Join(auth.Roles, ", ")
}

func validRole(role any) (string, bool) {
	name, ok := role.(string)
	return name, ok && slices.Contains(auth.Roles, name)
}

// refuse is access.refuse, as a Reply.
func (s *Service) refuse(role, what string) Reply {
	if role == "" {
		role = "none"
	}
	s.Logger.Warn("Refused " + what + " for role " + role)
	return msg(http.StatusForbidden, "This account's role may not use this endpoint")
}

// credentials reads username and password the way the create-user branches use them: missing
// when either is falsy, and failing like Python when a truthy one is not a string.
func credentials(data map[string]any) (username, password string, reply *Reply) {
	if !truthy(data["username"]) || !truthy(data["password"]) {
		missing := msg(http.StatusBadRequest, "Missing username or password")
		return "", "", &missing
	}
	username, okUser := data["username"].(string)
	password, okPass := data["password"].(string)
	if !okUser || !okPass {
		failed := internalError()
		return "", "", &failed
	}
	return username, password, nil
}

// optionalAccount is verify_jwt_in_request(optional=True) with the user lookup: nil user and nil
// reply when no token was sent.
func (s *Service) optionalAccount(ctx context.Context, authorization string) (*auth.User, *Reply) {
	token, missing, refusal := auth.ParseAuthorization(authorization)
	if missing {
		return nil, nil
	}
	if refusal == nil {
		var user *auth.User
		var err error
		if user, _, err = s.Store.Verify(ctx, token); err == nil {
			return user, nil
		}
		if !errors.As(err, &refusal) {
			failed := internalError()
			return nil, &failed
		}
	}
	reply := msg(refusal.Status, refusal.Message)
	return nil, &reply
}

// CreateUser is restapi.create_user.
func (s *Service) CreateUser(ctx context.Context, authorization string, body Body) Reply {
	exists, err := s.Store.AnyUser(ctx)
	if err != nil {
		s.Logger.Error(fmt.Sprintf("Error checking for users: %s", err))
		return msg(http.StatusUnauthorized, fmt.Sprintf("User creation error: %s", err))
	}
	if !exists {
		return s.bootstrapFirstAdmin(ctx, body)
	}
	caller, fail := s.optionalAccount(ctx, authorization)
	if fail != nil {
		return *fail
	}
	if caller == nil {
		return msg(http.StatusUnauthorized, "Authentication required")
	}
	if !httpx.May(caller.Role, "create-user") {
		return s.refuse(caller.Role, "create-user")
	}
	data, fail := body.Object()
	if fail != nil {
		return *fail
	}
	var roleValue any = auth.RoleEngineer
	if value, present := data["role"]; present {
		roleValue = value
	}
	role, ok := validRole(roleValue)
	if !ok {
		return msg(http.StatusBadRequest, invalidRoleMessage(roleValue))
	}
	if value, fail := body.JSON(); fail != nil || !isObject(value) {
		return internalError()
	}
	username, password, fail := credentials(data)
	if fail != nil {
		return *fail
	}
	clash, err := s.Store.UserByUsername(ctx, username)
	if err != nil {
		return internalError()
	}
	if clash != nil {
		return msg(http.StatusConflict, "Username already exists")
	}
	id, err := s.Store.CreateUser(ctx, username, password, role)
	if err != nil {
		return internalError()
	}
	s.Logger.Warn(fmt.Sprintf("Account %s created with role %s by %s", username, role, caller.Username))
	return Reply{Status: http.StatusCreated, Body: map[string]any{"msg": "User created", "id": id, "role": role}}
}

// bootstrapFirstAdmin is restapi._bootstrap_first_admin.
func (s *Service) bootstrapFirstAdmin(ctx context.Context, body Body) Reply {
	defer s.Store.LockBootstrap()()
	open, err := s.Store.BootstrapOpen(ctx)
	if err != nil {
		return internalError()
	}
	if !open {
		return msg(http.StatusUnauthorized, "Authentication required")
	}
	data, fail := body.Object()
	if fail != nil {
		return *fail
	}
	username, password, fail := credentials(data)
	if fail != nil {
		return *fail
	}
	id, created, err := s.Store.CreateFirstAdmin(ctx, username, password)
	if err != nil {
		return internalError()
	}
	if !created {
		return msg(http.StatusUnauthorized, "Authentication required")
	}
	return Reply{Status: http.StatusCreated, Body: map[string]any{"msg": "User created", "id": id, "role": auth.RoleAdmin}}
}

// GetUser is restapi.get_user_info, after access.allow.
func (s *Service) GetUser(ctx context.Context, id int64) Reply {
	user, err := s.Store.UserByID(ctx, id)
	if err != nil {
		s.Logger.Error(fmt.Sprintf("Error retrieving user: %s", err))
		return msg(http.StatusInternalServerError, fmt.Sprintf("User retrieval error: %s", err))
	}
	if user == nil {
		return msg(http.StatusNotFound, "User not found")
	}
	return Reply{Status: http.StatusOK, Body: userDict(user)}
}

// ListUsers is restapi.get_users_info: the list for engineering roles, and whether any account
// exists for a caller without a token in force.
func (s *Service) ListUsers(ctx context.Context, authorization string) Reply {
	var caller *auth.User
	if token, _, refusal := auth.ParseAuthorization(authorization); refusal == nil {
		// Any failure of verify_jwt_in_request falls back to the existence answer.
		if user, _, err := s.Store.Verify(ctx, token); err == nil {
			caller = user
		}
	}
	if caller == nil {
		exists, err := s.Store.AnyUser(ctx)
		if err != nil {
			return msg(http.StatusInternalServerError, "User retrieval error")
		}
		if !exists {
			return msg(http.StatusNotFound, "No users found")
		}
		return msg(http.StatusOK, "Users found")
	}
	if !httpx.May(caller.Role, "get-users-info") {
		return s.refuse(caller.Role, "get-users-info")
	}
	users, err := s.Store.ListUsers(ctx)
	if err != nil {
		s.Logger.Error(fmt.Sprintf("Error retrieving users: %s", err))
		return msg(http.StatusInternalServerError, "User retrieval error")
	}
	list := make([]map[string]any, 0, len(users))
	for i := range users {
		list = append(list, userDict(&users[i]))
	}
	return Reply{Status: http.StatusOK, Body: list}
}

// Whoami is restapi.whoami.
func (s *Service) Whoami(caller *auth.User) Reply {
	return Reply{Status: http.StatusOK, Body: userDict(caller)}
}

// UpdateInput is an update-user request.
type UpdateInput struct {
	Caller     *auth.User
	TargetID   int64
	Body       Body
	RemoteAddr string
}

// UpdateUser is restapi.update_user, after access.allow.
func (s *Service) UpdateUser(ctx context.Context, in UpdateInput) Reply {
	value, fail := in.Body.JSON()
	if fail != nil {
		return *fail
	}
	target, err := s.Store.UserByID(ctx, in.TargetID)
	if err != nil {
		return internalError()
	}
	if target == nil {
		return msg(http.StatusNotFound, "User not found")
	}
	caller := in.Caller
	callerIsAdmin := caller.IsAdmin()
	isSelf := caller.ID == target.ID
	if !callerIsAdmin && !isSelf {
		return msg(http.StatusForbidden, "You can only edit your own account")
	}
	data, ok := value.(map[string]any)
	if !truthy(value) {
		data = map[string]any{}
	} else if !ok {
		return internalError()
	}
	newUsername, hasUsername := present(data, "username")
	newPassword, hasPassword := present(data, "password")
	newRole, hasRole := present(data, "role")
	if hasUsername && !httpx.May(caller.Role, "rename-account") {
		return s.refuse(caller.Role, "rename-account")
	}
	if !hasUsername && !hasPassword && !hasRole {
		return msg(http.StatusBadRequest, "No fields to update")
	}

	var changes auth.UserChanges
	previousRole, username := target.Role, target.Username
	role := previousRole
	if hasRole {
		if !callerIsAdmin {
			return msg(http.StatusForbidden, "Only an admin can change roles")
		}
		name, ok := validRole(newRole)
		if !ok {
			return msg(http.StatusBadRequest, invalidRoleMessage(newRole))
		}
		if target.IsAdmin() && name != auth.RoleAdmin {
			admins, err := s.Store.AdminCount(ctx)
			if err != nil {
				return internalError()
			}
			if admins <= 1 {
				return msg(http.StatusConflict, "Cannot demote the last remaining admin")
			}
		}
		role, changes.Role = name, &name
	}
	if hasUsername {
		name, ok := newUsername.(string)
		if !ok {
			return internalError()
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return msg(http.StatusBadRequest, "Username cannot be empty")
		}
		clash, err := s.Store.UserByUsername(ctx, name)
		if err != nil {
			return internalError()
		}
		if clash != nil && clash.ID != target.ID {
			return msg(http.StatusConflict, "Username already exists")
		}
		username, changes.Username = name, &name
	}
	if hasPassword {
		if reply := s.checkNewPassword(ctx, data, newPassword, isSelf, target, username, in.RemoteAddr); reply != nil {
			return *reply
		}
		password, ok := newPassword.(string)
		if !ok {
			return internalError()
		}
		changes.Password = &password
	}
	if err := s.Store.UpdateUser(ctx, target.ID, changes); err != nil {
		return internalError()
	}
	target.Username, target.Role = username, role
	callerName := caller.Username
	if isSelf {
		callerName = username
	}
	roleChanged := role != previousRole
	if roleChanged {
		s.Logger.Warn(fmt.Sprintf("Role of account %s changed from %s to %s by %s", username, previousRole, role, callerName))
	}
	if hasPassword || roleChanged {
		reason := "password changed"
		if roleChanged {
			reason = "role changed"
		}
		cutoff, err := s.Store.EndAccountSessions(ctx, target.ID, reason)
		if err != nil {
			return internalError()
		}
		if err := s.Store.SetSessionsValidAfter(ctx, target.ID, cutoff); err != nil {
			return internalError()
		}
	}
	return Reply{Status: http.StatusOK, Body: map[string]any{"msg": "User updated successfully", "user": userDict(target)}}
}

// checkNewPassword is the password branch of update_user before set_password: nil to go ahead.
func (s *Service) checkNewPassword(ctx context.Context, data map[string]any, newPassword any, isSelf bool,
	target *auth.User, username, address string) *Reply {
	if !truthy(newPassword) {
		reply := msg(http.StatusBadRequest, "Password cannot be empty")
		return &reply
	}
	if !isSelf {
		return nil
	}
	current := data["current_password"]
	if !truthy(current) {
		reply := msg(http.StatusBadRequest, "Current password is required")
		return &reply
	}
	key := auth.ThrottleKey(address)
	lock := s.Store.ThrottleLock(key)
	lock.Lock()
	defer lock.Unlock()
	if held := s.throttled(ctx, key, "password check", username, address); held != nil {
		return held
	}
	password, ok := current.(string)
	if !ok {
		reply := internalError()
		return &reply
	}
	if !auth.CheckPassword(target.PasswordHash, password, s.Store.Secrets.Pepper) {
		if err := s.Store.RecordFailure(ctx, key, s.Store.NowSeconds()); err != nil {
			reply := internalError()
			return &reply
		}
		s.Logger.Warn("Wrong current password for " + username)
		reply := msg(http.StatusForbidden, "Current password is incorrect")
		return &reply
	}
	return nil
}

func isObject(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

// present is "data.get(key) is not None".
func present(data map[string]any, key string) (any, bool) {
	value, ok := data[key]
	return value, ok && value != nil
}

// throttled is restapi._throttled: a 429 when an attempt on key comes before its allowed time.
func (s *Service) throttled(ctx context.Context, key, what, username, address string) *Reply {
	wait, err := s.Store.ThrottleWait(ctx, key, s.Store.NowSeconds())
	if err != nil {
		reply := internalError()
		return &reply
	}
	if wait <= 0 {
		return nil
	}
	s.Logger.Warn(fmt.Sprintf("Throttled a %s for %s from %s", what, username, address))
	reply := msg(http.StatusTooManyRequests, fmt.Sprintf("Too many failed attempts. Try again in %d s.", wait))
	reply.RetryAfter = wait
	return &reply
}

// DeleteUser is restapi.delete_user, after access.allow.
func (s *Service) DeleteUser(ctx context.Context, caller *auth.User, id int64) Reply {
	user, err := s.Store.UserByID(ctx, id)
	if err != nil {
		s.Logger.Error(fmt.Sprintf("Error retrieving user: %s", err))
		return msg(http.StatusInternalServerError, fmt.Sprintf("User retrieval error: %s", err))
	}
	if user == nil {
		return msg(http.StatusNotFound, "User not found")
	}
	if !caller.IsAdmin() {
		return msg(http.StatusForbidden, "Admin privileges required")
	}
	if caller.ID == user.ID {
		return msg(http.StatusForbidden, "You cannot delete your own account")
	}
	if _, err := s.Store.EndAccountSessions(ctx, user.ID, "account deleted"); err != nil {
		return internalError()
	}
	if err := s.Store.DeleteUser(ctx, user.ID); err != nil {
		return internalError()
	}
	s.Logger.Warn(fmt.Sprintf("Account %s deleted by %s", user.Username, caller.Username))
	return msg(http.StatusOK, fmt.Sprintf("User %s deleted successfully", user.Username))
}

// Login is restapi.login: throttled per client address, a new session and its token.
func (s *Service) Login(ctx context.Context, body Body, address string) Reply {
	data, ok := body.Silent().(map[string]any)
	if !ok {
		return msg(http.StatusBadRequest, "The request body must be a JSON object")
	}
	username, okUser := data["username"].(string)
	password, okPass := data["password"].(string)
	if !okUser || !okPass {
		return Reply{Status: http.StatusUnauthorized, Body: "Wrong username or password"}
	}
	key := auth.ThrottleKey(address)
	user, issued, reply := s.checkSignIn(ctx, key, username, password, address)
	if reply != nil {
		return *reply
	}
	if err := s.Store.Purge(ctx, s.Store.NowSeconds()); err != nil {
		return internalError()
	}
	sid, err := s.Store.StartSession(ctx, user.ID)
	if err != nil {
		return internalError()
	}
	token, err := s.Store.IssueToken(user.ID, sid, issued)
	if err != nil {
		return internalError()
	}
	return Reply{Status: http.StatusOK, Body: map[string]string{"access_token": token}}
}

// checkSignIn is the part of login under the throttle lock.
func (s *Service) checkSignIn(ctx context.Context, key, username, password, address string) (*auth.User, int64, *Reply) {
	lock := s.Store.ThrottleLock(key)
	lock.Lock()
	defer lock.Unlock()
	if held := s.throttled(ctx, key, "sign-in", username, address); held != nil {
		return nil, 0, held
	}
	issued := s.Store.NowMilli()
	user, err := s.Store.UserByUsername(ctx, username)
	if err != nil {
		s.Logger.Error(fmt.Sprintf("Error retrieving user: %s", err))
		reply := msg(http.StatusInternalServerError, fmt.Sprintf("User retrieval error: %s", err))
		return nil, 0, &reply
	}
	if user == nil || !auth.CheckPassword(user.PasswordHash, password, s.Store.Secrets.Pepper) {
		if err := s.Store.RecordFailure(ctx, key, s.Store.NowSeconds()); err != nil {
			reply := internalError()
			return nil, 0, &reply
		}
		s.Logger.Warn(fmt.Sprintf("Failed sign-in for %s from %s", username, address))
		reply := Reply{Status: http.StatusUnauthorized, Body: "Wrong username or password"}
		return nil, 0, &reply
	}
	return user, issued, nil
}

// Renew is restapi.renew: the presented token revoked as rotated and a successor issued.
func (s *Service) Renew(ctx context.Context, caller *auth.User, presented *auth.Claims) Reply {
	sid, issued, ok, err := s.Store.Rotate(ctx, presented)
	if err != nil {
		return internalError()
	}
	if !ok {
		return msg(http.StatusUnauthorized, "This token was already renewed")
	}
	if err := s.Store.Purge(ctx, s.Store.NowSeconds()); err != nil {
		return internalError()
	}
	token, err := s.Store.IssueToken(caller.ID, sid, issued)
	if err != nil {
		return internalError()
	}
	s.Store.NotifyRotated(presented.JTI, token)
	return Reply{Status: http.StatusOK, Body: map[string]string{"access_token": token}}
}

// Logout is restapi.logout.
func (s *Service) Logout(ctx context.Context, presented *auth.Claims) Reply {
	if err := s.Store.SignOut(ctx, presented); err != nil {
		return internalError()
	}
	return msg(http.StatusOK, "User logged out successfully")
}
