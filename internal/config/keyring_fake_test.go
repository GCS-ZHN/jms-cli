package config

import (
	"sync"
)

type fakeKeyring struct {
	mu        sync.Mutex
	data      map[string]string
	sets      int
	gets      int
	deletes   int
	setErr    func(account, secret string) error
	getErr    func(account string) error
	deleteErr func(account string) error
}

func newFakeKeyring() *fakeKeyring {
	return &fakeKeyring{data: make(map[string]string)}
}

func (f *fakeKeyring) Set(account, secret string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
	if f.setErr != nil {
		if err := f.setErr(account, secret); err != nil {
			return err
		}
	}
	f.data[account] = secret
	return nil
}

func (f *fakeKeyring) Get(account string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.getErr != nil {
		if err := f.getErr(account); err != nil {
			return "", err
		}
	}
	value, ok := f.data[account]
	if !ok {
		return "", ErrSecretNotFound
	}
	return value, nil
}

func (f *fakeKeyring) Delete(account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if f.deleteErr != nil {
		if err := f.deleteErr(account); err != nil {
			return err
		}
	}
	delete(f.data, account)
	return nil
}

func (f *fakeKeyring) counts() (sets, gets, deletes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sets, f.gets, f.deletes
}

func (f *fakeKeyring) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets, f.gets, f.deletes = 0, 0, 0
}

func (f *fakeKeyring) snapshot() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.data))
	for k, v := range f.data {
		out[k] = v
	}
	return out
}
