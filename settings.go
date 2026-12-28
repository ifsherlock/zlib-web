package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"zhishi/web/internal/catalog"
)

// Only this disk representation is serialized, inside the encrypted settings.
type savedSession struct{ ID, Key string }

type preferences struct {
	Folder   string
	Host     string
	Accounts map[string]savedSession
}

func (p preferences) session() catalog.Session {
	s := p.Accounts[p.Host]
	return catalog.Session{ID: s.ID, Key: s.Key}
}

// Published preferences are immutable, including for in-flight requests.
func (p *preferences) setSession(s catalog.Session) {
	p.Accounts = maps.Clone(p.Accounts)
	if s == (catalog.Session{}) {
		delete(p.Accounts, p.Host)
		return
	}
	if p.Accounts == nil {
		p.Accounts = make(map[string]savedSession)
	}
	p.Accounts[p.Host] = savedSession{ID: s.ID, Key: s.Key}
}

type diskSettings struct {
	folder string
	box    cipher.AEAD
	hosts  []string
}

const defaultBookHost = "zlib.bz"

// Keep the deployment host first. It also anchors the original settings key.
func serviceHosts(defaultHost string) []string {
	hosts := []string{defaultHost}
	for _, host := range []string{
		defaultBookHost, "librella.tw", "lexlib.tw", "lexlib.fi", "bookabooki.fi",
		"librella.fi", "bookabooki.tw", "z-lib.by", "z-library.ec",
	} {
		if host != defaultHost {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func settingsStore(folder, password, defaultHost string) (diskSettings, error) {
	if err := os.MkdirAll(folder, 0700); err != nil {
		return diskSettings{}, err
	}
	key := sha256.Sum256([]byte("zhishi-web settings v1\x00" + password + "\x00" + defaultHost))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return diskSettings{}, err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	return diskSettings{folder, box, serviceHosts(defaultHost)}, err
}

func (s diskSettings) load() (preferences, error) {
	b, err := os.ReadFile(filepath.Join(s.folder, "settings.bin"))
	if errors.Is(err, fs.ErrNotExist) {
		return preferences{Host: s.hosts[0]}, nil
	}
	if err != nil {
		return preferences{}, err
	}
	plain, err := s.box.Open(nil, nil, b, nil)
	if err != nil {
		return preferences{}, errors.New("无法读取已保存的设置，请检查 WEB_PASSWORD 或 ZLIB_HOST 是否变化")
	}
	var current struct {
		preferences
		ID, Key string // Versions with a fixed host stored one session at the top level.
	}
	if err = json.Unmarshal(plain, &current); err != nil {
		return preferences{}, errors.New("设置文件已损坏")
	}
	if current.Host == "" {
		current.Host = s.hosts[0]
		if current.ID != "" && current.Key != "" {
			current.setSession(catalog.Session{ID: current.ID, Key: current.Key})
		}
	}
	if !slices.Contains(s.hosts, current.Host) {
		return preferences{}, errors.New("已保存的服务域名不在允许列表中")
	}
	return current.preferences, nil
}

func (s diskSettings) save(current preferences) error {
	b, err := json.Marshal(current)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.folder, ".settings-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(f.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Print("临时设置文件清理失败")
		}
	}()
	_, writeErr := f.Write(s.box.Seal(nil, nil, b, nil))
	err = errors.Join(writeErr, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(s.folder, "settings.bin"))
}

func validateFolder(folder string) error {
	if folder == "" {
		return nil
	}
	if !fs.ValidPath(folder) || folder == "." || len(folder) > 512 || !utf8.ValidString(folder) {
		return errors.New("只允许填写下载目录内的相对路径")
	}
	for part := range strings.SplitSeq(folder, "/") {
		if strings.HasPrefix(part, ".") || part != strings.TrimSpace(part) || strings.HasSuffix(part, ".") || len(part) > 180 || strings.ContainsAny(part, "\\:*?\"<>|") || strings.ContainsFunc(part, func(r rune) bool { return r < ' ' }) {
			return errors.New("文件夹名称包含不支持的字符")
		}
	}
	return nil
}

func prepareFolder(root *os.Root, folder string, create bool) (*os.Root, error) {
	if err := validateFolder(folder); err != nil {
		return nil, err
	}
	if folder == "" {
		folder = "."
	}
	if create && folder != "." {
		if err := root.MkdirAll(folder, 0775); err != nil {
			return nil, errors.New("无法创建下载目录，请检查挂载和权限")
		}
	}
	return root.OpenRoot(folder)
}

func writable(root *os.Root) error {
	f, name, err := reservePart(root, rand.Text())
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), root.Remove(name))
}
