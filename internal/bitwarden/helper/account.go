package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// accountFile, in the state directory, is the one file that says which account
// is set up. It holds the master password, so the vault opens after a restart
// with nobody there. The directory is 0700 and owned by the helper's user.
const accountFile = "account.json"

// dataPrefix starts the name of each bw data directory.
const dataPrefix = "bw-"

// account is accountFile's content. DataDir names the bw data directory this
// login lives in; replacing the file switches the account in one step, so a
// failed or interrupted set-up leaves the earlier account whole.
type account struct {
	Server   string `json:"server"`
	Email    string `json:"email"`
	Password string `json:"password"`
	DataDir  string `json:"dataDir"`
}

// store keeps the account in dir.
type store struct{ dir string }

// load returns the account, or nil when none is set up.
func (s store) load() (*account, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, accountFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a account
	if err := json.Unmarshal(b, &a); err != nil {
		// The JSON error could quote the file, which holds the password.
		return nil, fmt.Errorf("%s is damaged: set the account up again", accountFile)
	}
	return &a, nil
}

// save makes a the account, atomically and durably.
func (s store) save(a account) error {
	b, err := json.Marshal(a) //nolint:gosec // G117: this file is where the password is kept (0600, the helper's own user)
	if err != nil {
		return err
	}
	return s.write(accountFile, b)
}

// write replaces the file name with b, atomically and durably.
func (s store) write(name string, b []byte) error {
	tmp := filepath.Join(s.dir, name+".new")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(tmp, filepath.Join(s.dir, name))
	}
	if err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return s.syncDir()
}

// remove deletes the account, every vault copy, what was remembered and the
// registered devices.
func (s store) remove() error {
	var errs []error
	for _, name := range []string{accountFile, rememberedFile, devicesFile} {
		for _, file := range []string{name, name + ".new"} {
			if err := os.Remove(filepath.Join(s.dir, file)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	errs = append(errs, s.dropKept(nil), s.syncDir(), s.sweep(""))
	return errors.Join(errs...)
}

// sweep deletes every bw data directory but keep: what a replaced account, or
// a set-up that was cut off, left behind.
func (s store) sweep(keep string) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), dataPrefix) && e.Name() != keep {
			errs = append(errs, os.RemoveAll(filepath.Join(s.dir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

func (s store) syncDir() error {
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
