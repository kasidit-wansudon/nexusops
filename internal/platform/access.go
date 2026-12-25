package platform

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/auth/apikey"
	"github.com/kasidit-wansudon/nexusops/internal/auth/oauth"
	"github.com/kasidit-wansudon/nexusops/internal/auth/session"
	"github.com/kasidit-wansudon/nexusops/internal/team/activity"
	"github.com/kasidit-wansudon/nexusops/internal/team/member"
	"github.com/kasidit-wansudon/nexusops/internal/team/role"
)

const adminID = "admin"

// prepareUsers makes sure that there is a way in: the admin account with its
// key, and the users named in the settings.
func (s *Service) prepareUsers() (newKey string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.state.Users[adminID] == nil {
		s.state.Users[adminID] = &User{ID: adminID, Provider: "key", Login: adminID, Name: "Administrator", CreatedAt: now}
	}
	s.state.Users[adminID].Role = "owner"
	for id, r := range s.cfg.AllowedUsers {
		if u := s.state.Users[id]; u != nil {
			u.Role = r
			continue
		}
		s.state.Users[id] = newUser(id, r)
	}

	if s.cfg.AdminKey != "" {
		key, err := s.keys.Add(s.cfg.AdminKey, "admin key from the settings", "", adminID, nil)
		if err != nil {
			return "", err
		}
		if old := s.state.AdminKeyID; old != "" && old != key.ID {
			_ = s.keys.Revoke(old)
		}
		s.state.AdminKeyID = key.ID
		s.keys.Renew(key.ID)
		return "", nil
	}
	if k, ok := s.keys.Get(s.state.AdminKeyID); ok && !k.Revoked && time.Now().Before(k.ExpiresAt) {
		return "", nil
	}
	key, err := s.keys.Generate("admin key", "", adminID, nil)
	if err != nil {
		return "", err
	}
	s.state.AdminKeyID = key.ID
	return key.Key, nil
}

func newUser(id, r string) *User {
	provider, login, _ := strings.Cut(id, ":")
	return &User{ID: id, Provider: provider, Login: login, Name: login, Role: r, CreatedAt: time.Now()}
}

// Authenticate turns a session token or an API key into an Actor.
func (s *Service) Authenticate(token string) (Actor, error) {
	var a Actor
	if sess, err := s.Sessions.Get(token); err == nil {
		a = Actor{UserID: sess.UserID}
	} else if key, err := s.keys.Validate(token); err == nil {
		a = Actor{UserID: key.UserID, Scope: key.Permissions, Project: key.ProjectID}
	} else {
		return Actor{}, errors.New("the token is not valid")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.state.Users[a.UserID]
	if u == nil {
		return Actor{}, errors.New("the user does not exist any more")
	}
	now := time.Now()
	u.LastActive = &now
	return a, nil
}

// Allowed reports whether an actor has a permission. An empty project asks for
// the permission on the whole platform.
func (s *Service) Allowed(a Actor, project string, p role.Permission) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowed(a, project, p)
}

// allowed looks at the role of the user on the platform, in the project and in
// the team of the project. The best one counts. The limits of an API key come on
// top. The caller holds s.mu.
func (s *Service) allowed(a Actor, project string, p role.Permission) bool {
	if a.Project != "" && a.Project != project {
		return false
	}
	if len(a.Scope) > 0 {
		found := false
		for _, scope := range a.Scope {
			found = found || scope == string(p)
		}
		if !found {
			return false
		}
	}
	u := s.state.Users[a.UserID]
	if u == nil {
		return false
	}
	roles := []string{u.Role}
	if pr := s.state.Projects[project]; pr != nil {
		roles = append(roles, pr.Members[u.ID])
		if pr.TeamID != "" {
			roles = append(roles, s.teams.RoleOf(pr.TeamID, u.ID))
		}
	}
	for _, name := range roles {
		if r := s.roles[name]; r != nil && r.HasPermission(p) {
			return true
		}
	}
	return false
}

// mayJoin decides about the rooms of the live connection.
func (s *Service) mayJoin(userID, room string) bool {
	if room == "all" {
		return s.Allowed(Actor{UserID: userID}, "", role.ProjectRead)
	}
	if project, ok := strings.CutPrefix(room, "project:"); ok {
		return s.Allowed(Actor{UserID: userID}, project, role.ProjectRead)
	}
	return false
}

// SignIn starts a session for somebody who has proved to a provider who they
// are. Only users that have been added before are let in.
func (s *Service) SignIn(provider string, ou *oauth.OAuthUser) (*session.Session, error) {
	id := provider + ":" + strings.ToLower(ou.Login)
	external := fmt.Sprint(ou.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.state.Users[id]
	if u == nil {
		return nil, fmt.Errorf("%w: %s has no access to this server", ErrDenied, id)
	}
	// A login can be given up and taken by somebody else; the number cannot.
	if u.ExternalID != "" && u.ExternalID != external {
		return nil, fmt.Errorf("%w: %s is a different account than before", ErrDenied, id)
	}
	u.ExternalID = external
	if ou.Name != "" {
		u.Name = ou.Name
	}
	u.Email, u.AvatarURL = ou.Email, ou.AvatarURL
	sess, err := s.Sessions.Create(id, nil)
	if err != nil {
		return nil, err
	}
	s.save()
	return sess, s.saveErr
}

// Me returns the user behind an actor.
func (s *Service) Me(a Actor) (*User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.state.Users[a.UserID]
	if u == nil {
		return nil, notFound("user", a.UserID)
	}
	cp := *u
	return &cp, nil
}

// Users returns everybody who may sign in.
func (s *Service) Users() []*User {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*User, 0, len(s.state.Users))
	for _, u := range s.state.Users {
		cp := *u
		list = append(list, &cp)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	return list
}

// AddUser lets somebody sign in with GitHub or GitLab.
func (s *Service) AddUser(a Actor, provider, login, r string) (*User, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	if (provider != "github" && provider != "gitlab") || login == "" || strings.ContainsAny(login, " :/@") {
		return nil, invalid("give the provider (github or gitlab) and the login name")
	}
	if s.roles[r] == nil {
		return nil, invalid("unknown role %q", r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := provider + ":" + login
	if s.state.Users[id] != nil {
		return nil, conflict("%s has access already", id)
	}
	u := newUser(id, r)
	s.state.Users[id] = u
	s.record(activity.EventMemberAdded, a.UserID, "", fmt.Sprintf("added %s as %s", id, r))
	s.save()
	cp := *u
	return &cp, s.saveErr
}

// SetUserRole changes the role on the platform.
func (s *Service) SetUserRole(a Actor, id, r string) (*User, error) {
	if s.roles[r] == nil {
		return nil, invalid("unknown role %q", r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.state.Users[id]
	if u == nil {
		return nil, notFound("user", id)
	}
	if id == adminID {
		return nil, invalid("the administrator always is an owner")
	}
	u.Role = r
	s.record(activity.EventMemberRoleChanged, a.UserID, "", fmt.Sprintf("made %s %s", id, r))
	s.save()
	cp := *u
	return &cp, s.saveErr
}

// RemoveUser takes all access away: sessions, API keys and memberships.
func (s *Service) RemoveUser(a Actor, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Users[id] == nil {
		return notFound("user", id)
	}
	if id == adminID {
		return invalid("the administrator cannot be removed")
	}
	delete(s.state.Users, id)
	s.Sessions.DeleteUser(id)
	for _, k := range s.keys.List(id) {
		_ = s.keys.Revoke(k.ID)
	}
	s.teams.RemoveUser(id)
	for _, p := range s.state.Projects {
		delete(p.Members, id)
	}
	s.record(activity.EventMemberRemoved, a.UserID, "", "removed "+id)
	s.save()
	return s.saveErr
}

// SetProjectRole gives a user a role in one project; an empty role removes it.
func (s *Service) SetProjectRole(a Actor, project, user, r string) (*Project, error) {
	if r != "" && s.roles[r] == nil {
		return nil, invalid("unknown role %q", r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.state.Projects[project]
	if p == nil {
		return nil, notFound("project", project)
	}
	if s.state.Users[user] == nil {
		return nil, notFound("user", user)
	}
	if r == "" {
		delete(p.Members, user)
	} else {
		p.Members[user] = r
	}
	s.record(activity.EventMemberRoleChanged, a.UserID, project, fmt.Sprintf("set the role of %s to %q", user, r))
	s.save()
	return p.clone(), s.saveErr
}

// CreateKey creates an API key for the actor. A key made with a limited key
// cannot do more than that one.
func (s *Service) CreateKey(a Actor, name, project string, scope []string) (*apikey.APIKey, error) {
	if strings.TrimSpace(name) == "" {
		return nil, invalid("the key needs a name")
	}
	if a.Project != "" || len(a.Scope) > 0 {
		return nil, fmt.Errorf("%w: a limited key cannot create keys", ErrDenied)
	}
	for _, p := range scope {
		known := false
		for _, all := range role.AllPermissions {
			known = known || p == string(all)
		}
		if !known {
			return nil, invalid("unknown permission %q", p)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if project != "" && s.state.Projects[project] == nil {
		return nil, notFound("project", project)
	}
	key, err := s.keys.Generate(name, project, a.UserID, scope)
	if err != nil {
		return nil, err
	}
	s.save()
	return key, s.saveErr
}

// Keys lists the API keys of the actor.
func (s *Service) Keys(a Actor) []*apikey.APIKey {
	keys := s.keys.List(a.UserID)
	if keys == nil {
		keys = []*apikey.APIKey{}
	}
	return keys
}

// RevokeKey ends an API key of the actor.
func (s *Service) RevokeKey(a Actor, id string) error {
	if a.Project != "" || len(a.Scope) > 0 {
		return fmt.Errorf("%w: a limited key cannot manage keys", ErrDenied)
	}
	if k, ok := s.keys.Get(id); !ok || k.UserID != a.UserID || k.Revoked {
		return notFound("key", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.keys.Revoke(id)
	s.save()
	return s.saveErr
}

// ---------------------------------------------------------------------------
// Teams: a team that is set on a project gives its members their role there.
// ---------------------------------------------------------------------------

// Teams returns all teams for somebody who manages teams, else those the actor
// belongs to.
func (s *Service) Teams(a Actor) []*member.Team {
	if s.Allowed(a, "", role.TeamManage) {
		return s.teams.Snapshot()
	}
	list, _ := s.teams.ListTeams(a.UserID)
	if list == nil {
		list = []*member.Team{}
	}
	return list
}

// CreateTeam creates a team with the actor as its owner.
func (s *Service) CreateTeam(a Actor, name, description string) (*member.Team, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.teams.CreateTeam(strings.TrimSpace(name), description, a.UserID)
	if err != nil {
		return nil, invalid("%v", err)
	}
	s.save()
	return t, s.saveErr
}

// ManagesTeam reports whether the actor may change a team.
func (s *Service) ManagesTeam(a Actor, team string) bool {
	return s.Allowed(a, "", role.TeamManage) ||
		(a.Project == "" && len(a.Scope) == 0 && s.teams.RoleOf(team, a.UserID) == "owner")
}

// AddTeamMember adds an existing user to a team.
func (s *Service) AddTeamMember(a Actor, team, user, r string) (*member.Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Users[user] == nil {
		return nil, notFound("user", user)
	}
	m, err := s.teams.AddMember(team, user, r, a.UserID)
	if err != nil {
		return nil, invalid("%v", err)
	}
	s.record(activity.EventMemberAdded, a.UserID, "", fmt.Sprintf("added %s to a team as %s", user, r))
	s.save()
	return m, s.saveErr
}

// SetTeamRole changes the role of a member.
func (s *Service) SetTeamRole(team, memberID, r string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.teams.UpdateRole(team, memberID, r); err != nil {
		return invalid("%v", err)
	}
	s.save()
	return s.saveErr
}

// RemoveTeamMember removes a member from a team.
func (s *Service) RemoveTeamMember(team, memberID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.teams.RemoveMember(team, memberID); err != nil {
		return invalid("%v", err)
	}
	s.save()
	return s.saveErr
}
