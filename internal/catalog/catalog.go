// Package catalog implements the browser service's subset of the book EAPI.
package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Client uses a prevalidated mirror and the caller's restricted HTTP transport.
type Client struct {
	Host string
	HTTP *http.Client
}

// Session holds credentials in memory only. Its zero value selects public access.
type Session struct {
	ID  string `json:"-"`
	Key string `json:"-"`
}

// String keeps credentials out of formatted messages.
func (Session) String() string { return "[会话已隐藏]" }

// GoString also redacts the Go-syntax representation.
func (s Session) GoString() string { return s.String() }

func (s Session) valid() bool {
	for _, v := range []string{s.ID, s.Key} {
		if len(v) == 0 || len(v) > 1024 || strings.ContainsAny(v, "\",;\\") {
			return false
		}
		for _, r := range v {
			if r < '!' || r > '~' {
				return false
			}
		}
	}
	return true
}

// Book exposes only display fields and the opaque reference.
type Book struct {
	ID           string `json:"id"`
	Hash         string `json:"hash"`
	Title        string `json:"title"`
	Author       string `json:"author"`
	Cover        string `json:"cover"`
	Language     string `json:"language"`
	Extension    string `json:"extension"`
	Size         string `json:"size"`
	Year         string `json:"year"`
	Publisher    string `json:"publisher"`
	Description  string `json:"description"`
	Downloadable bool   `json:"downloadable"`
}

// Page carries one result set and whether another page is available.
type Page struct {
	Books []Book `json:"books"`
	More  bool   `json:"more"`
}

var (
	validID   = regexp.MustCompile("^[A-Za-z0-9]{1,32}$")
	validHash = regexp.MustCompile("^[A-Za-z0-9]{1,64}$")
	errRef    = errors.New("图书编号或校验码无效")
	errLogin  = errors.New("请先登录")
)

// ValidRef checks both path segments against BookMapper's reference rules.
func ValidRef(id, hash string) bool { return validID.MatchString(id) && validHash.MatchString(hash) }

type object = map[string]any

// Preserve numbers verbatim, especially IDs beyond float64's integer range.
func field(o object, k string) string {
	switch v := o[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	}
	return ""
}

func number(o object, k string, fallback int) int {
	v, err := strconv.Atoi(field(o, k))
	if err != nil {
		return fallback
	}
	return v
}

func standardHTTPS(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && (u.Port() == "" || u.Port() == "443") && !strings.HasSuffix(u.Host, ":")
}

func cover(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !standardHTTPS(u) || strings.Contains(u.Path, "//") || strings.HasSuffix(u.Path, "/cover-not-exists.png") {
		return ""
	}
	return raw
}

func mapBook(o object) (Book, bool) {
	id, hash := field(o, "id"), field(o, "hash")
	if !ValidRef(id, hash) {
		return Book{}, false
	}
	_, active := o["active"]
	_, deleted := o["deleted"]
	_, dl := o["dl"]
	summary := !active && !deleted && !dl
	return Book{
		ID: id, Hash: hash, Title: html.UnescapeString(cmp.Or(field(o, "title"), "未命名")),
		Author: html.UnescapeString(cmp.Or(field(o, "author"), field(o, "authors"))), Cover: cover(field(o, "cover")),
		Language: field(o, "language"), Extension: strings.ToLower(field(o, "extension")),
		Size: cmp.Or(field(o, "filesizeString"), field(o, "filesize")), Year: field(o, "year"),
		Publisher: html.UnescapeString(field(o, "publisher")), Description: field(o, "description"),
		Downloadable: summary || (number(o, "active", 1) != 0 && number(o, "deleted", 0) == 0 && field(o, "dl") != ""),
	}, true
}

// Login sends the password once, without redirecting or saving it.
func (c Client) Login(ctx context.Context, email, password string) (Session, error) {
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return Session{}, errors.New("请填写邮箱和密码")
	}
	root, cookies, err := c.api(ctx, Session{}, "/user/login", url.Values{"email": {email}, "password": {password}})
	if err != nil {
		return Session{}, err
	}
	user, _ := root["user"].(object)
	s := Session{
		ID:  cmp.Or(field(user, "id"), cookies["remix_userid"], field(root, "remix_userid"), field(root, "user_id")),
		Key: cmp.Or(field(user, "remix_userkey"), field(user, "remix_user_key"), cookies["remix_userkey"], cookies["remix_user_key"], field(root, "remix_userkey"), field(root, "remix_user_key")),
	}
	if !s.valid() {
		return Session{}, errors.New("登录响应缺少有效的会话信息")
	}
	return s, nil
}

// List requests popular, recommended, search or saved books. Pages start at one.
func (c Client) List(ctx context.Context, s Session, kind, q, language, extension string, page int) (Page, error) {
	page = max(page, 1)
	var path string
	var form url.Values
	switch kind {
	case "popular":
		path = "/book/most-popular"
	case "recommended", "saved":
		if !s.valid() {
			return Page{}, errLogin
		}
		path = "/user/book/" + kind
		if kind == "saved" {
			path += "?page=" + strconv.Itoa(page) + "&limit=50"
		}
	case "search":
		if strings.TrimSpace(q) == "" {
			return Page{}, errors.New("搜索关键词不能为空")
		}
		path = "/book/search"
		form = url.Values{"message": {strings.TrimSpace(q)}, "page": {strconv.Itoa(page)}, "limit": {"50"}}
		for k, v := range map[string]string{"languages[]": language, "extensions[]": extension} {
			if v = strings.TrimSpace(v); v != "" {
				form.Set(k, strings.ToLower(v))
			}
		}
	default:
		return Page{}, errors.New("未知图书列表")
	}
	root, _, err := c.api(ctx, s, path, form)
	if err != nil {
		return Page{}, err
	}
	rows, ok := root["books"].([]any)
	if !ok {
		return Page{}, errors.New("响应缺少图书列表")
	}
	books := make([]Book, 0, len(rows))
	for _, row := range rows {
		o, _ := row.(object)
		if b, ok := mapBook(o); ok {
			books = append(books, b)
		}
	}
	p, _ := root["pagination"].(object)
	current := number(p, "current", page)
	if current < 1 {
		current = page
	}
	more := (kind == "search" || kind == "saved") && len(books) > 0 && p["next"] != false && p["next"] != "false" && number(p, "total_pages", 0) > current
	return Page{Books: books, More: more}, nil
}

// Detail accepts either a wrapped or a top-level book.
func (c Client) Detail(ctx context.Context, s Session, id, hash string) (Book, error) {
	if !ValidRef(id, hash) {
		return Book{}, errRef
	}
	root, _, err := c.api(ctx, s, "/book/"+id+"/"+hash, nil)
	if err != nil {
		return Book{}, err
	}
	if o, ok := root["book"].(object); ok {
		root = o
	}
	b, ok := mapBook(root)
	if !ok || b.ID != id || b.Hash != hash {
		return Book{}, errors.New("返回的图书与请求不符")
	}
	return b, nil
}
