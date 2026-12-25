package bootstrap

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// membersZitadel extends the sso fake with the machine user, its organization roles and its token.
type membersZitadel struct {
	ssoZitadel
	user  bool
	roles []string
}

func (z *membersZitadel) api(ctx context.Context, host, token, method, path string, in, out any) (int, error) {
	set := func(v string) { _ = json.Unmarshal([]byte(v), out) }
	switch path {
	case "/management/v1/users/_search":
		body, _ := json.Marshal(in)
		z.calls = append(z.calls, method+" "+path+" "+string(body))
		if z.user {
			set(`{"result":[{"id":"m1"}]}`)
		} else {
			set(`{}`)
		}
		return 200, nil
	case "/management/v1/users/machine":
		z.calls = append(z.calls, method+" "+path)
		set(`{"userId":"m1"}`)
		return 200, nil
	case "/management/v1/orgs/me/members/_search":
		z.calls = append(z.calls, method+" "+path)
		if z.roles != nil {
			keys, _ := json.Marshal(z.roles)
			set(`{"result":[{"roles":` + string(keys) + `}]}`)
		} else {
			set(`{}`)
		}
		return 200, nil
	case "/management/v1/users/m1/pats":
		z.calls = append(z.calls, method+" "+path)
		set(`{"token":"members-pat"}`)
		return 200, nil
	}
	return z.ssoZitadel.api(ctx, host, token, method, path, in, out)
}

func TestConsoleMembersAccountIsCreatedWithItsTokenOnce(t *testing.T) {
	rec := ssoRecorder()
	in := NewInstaller(rec)
	in.sleep = func(time.Duration) {}
	z := &membersZitadel{ssoZitadel: ssoZitadel{project: true}}
	in.zitadel = z.api
	if err := in.EnsureConsoleMembers(context.Background(), "example.org", "devzone-sentinel"); err != nil {
		t.Fatal(err)
	}
	if got := rec.secrets["devzone-sentinel/sentinel-zitadel"]; got["token"] != "members-pat" || got["projectId"] != "p1" {
		t.Errorf("members secret = %v", got)
	}
	if c := z.called("POST /management/v1/users/machine"); len(c) != 1 {
		t.Errorf("machine user creation = %v", z.calls)
	}
	if c := z.called("POST /management/v1/orgs/me/members"); len(c) != 2 { // search and creation
		t.Errorf("organization roles = %v", z.calls)
	}

	z2 := &membersZitadel{ssoZitadel: ssoZitadel{project: true}, user: true, roles: []string{"ORG_USER_MANAGER", "ORG_OWNER_VIEWER"}}
	in.zitadel = z2.api
	if err := in.EnsureConsoleMembers(context.Background(), "example.org", "devzone-sentinel"); err != nil {
		t.Fatal(err)
	}
	for _, c := range z2.calls {
		if strings.Contains(c, "/pats") || strings.Contains(c, "/users/machine") || strings.HasPrefix(c, "PUT ") ||
			strings.HasPrefix(c, "POST /management/v1/orgs/me/members ") {
			t.Errorf("unexpected write on a configured account: %s", c)
		}
	}
}

func TestConsoleMembersAccountRolesAreRealigned(t *testing.T) {
	rec := ssoRecorder()
	in := NewInstaller(rec)
	in.sleep = func(time.Duration) {}
	z := &membersZitadel{ssoZitadel: ssoZitadel{project: true}, user: true, roles: []string{"ORG_OWNER"}}
	in.zitadel = z.api
	if err := in.EnsureConsoleMembers(context.Background(), "example.org", "devzone-sentinel"); err != nil {
		t.Fatal(err)
	}
	if c := z.called("PUT /management/v1/orgs/me/members/m1"); len(c) != 1 {
		t.Errorf("roles update = %v", z.calls)
	}
}
