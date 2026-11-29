// Package envconf reads configuration from the environment and reports every
// problem at once, so a misconfigured container fails at startup with the
// full list instead of one error per restart.
package envconf

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"
)

// Reader accumulates errors while reading variables.
type Reader struct {
	Getenv func(string) string
	errs   []error
}

func New() *Reader { return &Reader{Getenv: os.Getenv} }

// Err returns every problem found, or nil.
func (r *Reader) Err() error { return errors.Join(r.errs...) }

func (r *Reader) String(key, def string) string {
	if v := r.Getenv(key); v != "" {
		return v
	}
	return def
}

func (r *Reader) Required(key string) string {
	v := r.Getenv(key)
	if v == "" {
		r.errs = append(r.errs, fmt.Errorf("%s is required", key))
	}
	return v
}

func (r *Reader) Duration(key string, def time.Duration) time.Duration {
	v := r.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		r.errs = append(r.errs, fmt.Errorf("%s: want a duration like 5s, got %q", key, v))
	}
	return d
}

func (r *Reader) URL(key string) *url.URL {
	v := r.Required(key)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		r.errs = append(r.errs, fmt.Errorf("%s: want an absolute http(s) URL, got %q", key, v))
		return nil
	}
	return u
}
