package catalog

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

// ImportCookie validates the two session fields against the configured mirror.
func (c Client) ImportCookie(ctx context.Context, value string) (Session, error) {
	r := &http.Request{Header: http.Header{"Cookie": {strings.TrimSpace(value)}}}
	s := Session{}
	for _, cookie := range r.Cookies() {
		switch cookie.Name {
		case "remix_userid":
			s.ID = cookie.Value
		case "remix_userkey", "remix_user_key":
			s.Key = cookie.Value
		}
	}
	if !s.valid() {
		return Session{}, errors.New("登录信息中缺少 remix_userid 或 remix_userkey")
	}
	if _, _, err := c.api(ctx, s, "/user/profile", nil); err != nil {
		return Session{}, err
	}
	return s, nil
}
