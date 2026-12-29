package helper

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"foci/internal/bitwarden"
	"foci/internal/signed"
)

// devicesFile, in the state directory, lists the devices whose signature
// counts (#3583).
const devicesFile = "devices.json"

// keyFile holds the helper's own private key, to which devices seal what the
// user types. It outlives the account, so that a device knows the helper again.
const keyFile = "helper.key"

// Wrong master passwords the helper takes in a registration. An agent can start
// one, so this bounds how many it can try.
const (
	maxWrong    = 5
	wrongWindow = time.Hour
)

type devices struct {
	List  []device    `json:"devices"`
	Wrong []time.Time `json:"wrong,omitempty"` // when a wrong password was tried
}

type device struct {
	Key   string    `json:"key"` // as in signed.Answer
	Name  string    `json:"name"`
	Added time.Time `json:"added"`
}

func (s store) devices() (devices, error) {
	var d devices
	b, err := os.ReadFile(filepath.Join(s.dir, devicesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil
	}
	if err == nil {
		if err = json.Unmarshal(b, &d); err != nil {
			err = fmt.Errorf("%s is damaged: %w", devicesFile, err)
		}
	}
	return d, err
}

func (s store) saveDevices(d devices) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.write(devicesFile, b)
}

// byID returns the place of a device in the list, or -1.
func (d devices) byID(id string) int {
	return slices.IndexFunc(d.List, func(x device) bool { return signed.KeyID(x.Key) == id })
}

func (d devices) has(key string) bool {
	return slices.ContainsFunc(d.List, func(x device) bool { return x.Key == key })
}

func (d devices) ids() []string {
	var out []string
	for _, x := range d.List {
		out = append(out, signed.KeyID(x.Key))
	}
	return out
}

// add puts a device in the list, once.
func (d *devices) add(key, name string) {
	d.List = slices.DeleteFunc(d.List, func(x device) bool { return x.Key == key })
	d.List = append(d.List, device{Key: key, Name: deviceName(name), Added: time.Now().UTC()})
}

// deviceName bounds a name that comes from the device.
func deviceName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '`' || r == '|' {
			return -1
		}
		return r
	}, name))
	if r := []rune(name); len(r) > 40 {
		name = string(r[:40])
	}
	if name == "" {
		return "a device"
	}
	return name
}

// tooManyWrong drops what is old from d.Wrong, and reports whether no further
// password is taken now.
func (d *devices) tooManyWrong() error {
	d.Wrong = slices.DeleteFunc(d.Wrong, func(t time.Time) bool { return time.Since(t) > wrongWindow })
	if len(d.Wrong) < maxWrong {
		return nil
	}
	return notApproved("%d wrong master passwords were tried, so no device can be registered before %s", len(d.Wrong), d.Wrong[0].Add(wrongWindow).Local().Format("15:04"))
}

// loadKey reads the helper's own key, and makes it at the first start.
func (s store) loadKey() (*ecdh.PrivateKey, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, keyFile))
	if errors.Is(err, fs.ErrNotExist) {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		return k, s.write(keyFile, []byte(base64.StdEncoding.EncodeToString(k.Bytes())))
	}
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(string(b))
	if err == nil {
		var k *ecdh.PrivateKey
		if k, err = ecdh.P256().NewPrivateKey(raw); err == nil {
			return k, nil
		}
	}
	return nil, fmt.Errorf("%s is damaged", keyFile) // not the error: it could quote the key
}

func notApproved(format string, args ...any) error {
	return &bitwarden.Error{Kind: bitwarden.KindNotApproved, Message: fmt.Sprintf(format, args...)}
}
