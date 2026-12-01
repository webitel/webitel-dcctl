package main

import (
	"context"

	"github.com/webitel/webitel-dcctl/internal/coord"
)

// silentVoter is a voter that holds nothing; the scenarios are only built here.
type silentVoter struct{}

func (silentVoter) Name() string { return "consul" }

func (silentVoter) Kind() coord.Kind { return coord.KindKV }

func (silentVoter) Get(context.Context, coord.Key) (coord.Entry, error) {
	return coord.Entry{}, coord.ErrNotFound
}

func (silentVoter) CAS(context.Context, coord.Key, []byte, coord.Version) error { return nil }
