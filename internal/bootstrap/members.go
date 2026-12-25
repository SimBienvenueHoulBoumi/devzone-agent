package bootstrap

import (
	"context"
	"net/http"
	"sort"
)

const (
	// membersUser : compte machine Zitadel de la page Membres de la console.
	membersUser = "devzone-sentinel"
	// MembersSecret : jeton du compte et identifiant du projet devzone, lus par la sentinelle.
	MembersSecret = "sentinel-zitadel"
)

// membersOrgRoles : gestion des comptes et des autorisations, lecture de l'organisation.
var membersOrgRoles = []string{"ORG_OWNER_VIEWER", "ORG_USER_MANAGER"}

// EnsureConsoleMembers prépare le compte de la page Membres : compte machine et rôles d'organisation, puis,
// seulement si le Secret namespace/sentinel-zitadel manque, un jeton rangé avec l'identifiant du projet devzone.
// Pourquoi ne jamais réémettre : un jeton déjà monté dans la sentinelle reste valable.
func (in *Installer) EnsureConsoleMembers(ctx context.Context, domain, namespace string) error {
	if err := in.cluster.EnsureNamespace(ctx, namespace); err != nil {
		return err
	}
	host := Request{Domain: domain}.Host("zitadel")
	return in.withZitadelAdmin(ctx, func(adminToken string) error {
		call := in.zitadelCall(ctx, host, adminToken)
		userID, err := membersAccount(call)
		if err != nil {
			return err
		}
		_, err = in.ensureSecret(ctx, secretSpec{namespace, MembersSecret, "Opaque", func() (map[string]string, error) {
			projectID, err := ssoProject(call)
			if err != nil {
				return nil, err
			}
			var pat struct {
				Token string `json:"token"`
			}
			if err := call(http.MethodPost, "/management/v1/users/"+userID+"/pats", map[string]any{}, &pat); err != nil {
				return nil, err
			}
			if pat.Token == "" {
				return nil, errZitadelNotReady
			}
			return map[string]string{"token": pat.Token, "projectId": projectID}, nil
		}})
		return err
	})
}

// membersAccount trouve ou crée le compte machine et aligne ses rôles d'organisation.
func membersAccount(call zitadelCaller) (string, error) {
	search := map[string]any{"queries": []any{map[string]any{
		"userNameQuery": map[string]any{"userName": membersUser, "method": "TEXT_QUERY_METHOD_EQUALS"},
	}}}
	var found idList
	if err := call(http.MethodPost, "/management/v1/users/_search", search, &found); err != nil {
		return "", err
	}
	var userID string
	if len(found.Result) > 0 {
		userID = found.Result[0].ID
	} else {
		var created struct {
			UserID string `json:"userId"`
		}
		if err := call(http.MethodPost, "/management/v1/users/machine", map[string]any{
			"userName":        membersUser,
			"name":            "devzone console",
			"description":     "Members page of the devzone console (devzone-sentinel)",
			"accessTokenType": "ACCESS_TOKEN_TYPE_BEARER",
		}, &created); err != nil {
			return "", err
		}
		userID = created.UserID
	}
	if userID == "" {
		return "", errZitadelNotReady
	}
	var members struct {
		Result []struct {
			Roles []string `json:"roles"`
		} `json:"result"`
	}
	memberSearch := map[string]any{"queries": []any{map[string]any{"userIdQuery": map[string]any{"userId": userID}}}}
	if err := call(http.MethodPost, "/management/v1/orgs/me/members/_search", memberSearch, &members); err != nil {
		return "", err
	}
	if len(members.Result) == 0 {
		return userID, call(http.MethodPost, "/management/v1/orgs/me/members", map[string]any{"userId": userID, "roles": membersOrgRoles}, nil)
	}
	have := append([]string(nil), members.Result[0].Roles...)
	sort.Strings(have)
	if equal(have, membersOrgRoles) {
		return userID, nil
	}
	return userID, call(http.MethodPut, "/management/v1/orgs/me/members/"+userID, map[string]any{"roles": membersOrgRoles}, nil)
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
