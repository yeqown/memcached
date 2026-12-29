package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// MemcachedServer is the legacy contexts.json address format.
type MemcachedServer struct {
	Host string
	Port int
}

func (s MemcachedServer) Address() string {
	return net.JoinHostPort(strings.Trim(strings.TrimPrefix(strings.TrimSpace(s.Host), "/"), "[]"), strconv.Itoa(s.Port))
}

type Profile struct {
	TLS                                         bool
	Auth, User                                  string
	Password                                    string `json:"-"`
	ID, Name, Environment, Target               string
	ReadOnly, Discovery, UDP                    bool
	Hash                                        string
	Seed                                        uint64
	Compression                                 string
	Threshold, Level                            int
	Dial, Read, Write, Refresh, Probe, Failures int
	MaxConns, MaxIdle, Lifetime, Idle           int
	Pins                                        []string
}

func DefaultProfile() Profile {
	return Profile{ID: uuid.NewString(), Auth: "None", Environment: "Local", Target: "localhost:11211", Hash: "CRC32", Compression: "none", Threshold: 1024,
		Dial: 3, Read: 5, Write: 5, Refresh: 60, Failures: 2, MaxConns: 10, MaxIdle: 2}
}
func (p Profile) Title() string {
	if p.Environment != "" {
		return p.Name + " · " + p.Environment
	}
	return p.Name
}

type Config struct {
	Version                 int
	Profiles                []Profile
	Active, Theme, Language string
	NoHistory               bool
	Width, Height           int
	Sidebar                 float64
}

func ConfigDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "memcached-gui"), nil
}

func Load(dir string) (Config, error) {
	var conf Config
	b, err := os.ReadFile(filepath.Join(dir, "desktop.json"))
	if err == nil {
		if err = json.Unmarshal(b, &conf); err != nil {
			return Config{}, err
		}
		if conf.Version != 1 {
			return Config{}, fmt.Errorf("unsupported settings version %d", conf.Version)
		}
		ids := map[string]bool{}
		for _, p := range conf.Profiles {
			if p.ID == "" || ids[p.ID] {
				return Config{}, errors.New("invalid profile ID")
			}
			ids[p.ID] = true
		}
		return conf, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return conf, err
	}
	conf.Version = 1
	// Keep the v2 source intact so a downgrade never sees a partial migration.
	b, err = os.ReadFile(filepath.Join(dir, "contexts.json"))
	if errors.Is(err, os.ErrNotExist) {
		return conf, nil
	}
	if err != nil {
		return conf, err
	}
	var old []struct {
		ID, Name string
		Servers  []MemcachedServer
	}
	if err = json.Unmarshal(b, &old); err != nil {
		return conf, err
	}
	for _, o := range old {
		p := DefaultProfile()
		if o.ID != "" {
			p.ID = o.ID
		}
		p.Name = o.Name
		var targets []string
		for _, v := range o.Servers {
			targets = append(targets, v.Address())
		}
		p.Target = strings.Join(targets, ",")
		if p.Target == "" {
			return Config{}, fmt.Errorf("no servers in %q", p.Name)
		}
		conf.Profiles = append(conf.Profiles, p)
	}
	return conf, nil
}

func (c Config) Save(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	c.Version = 1
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".desktop-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, "desktop.json"))
}
