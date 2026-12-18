// Package storage defines the interfaces for storing objects, references
// and any information related to a particular repository.
package storage

import (
	"errors"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// ErrReferenceHasChanged is returned when an atomic compare-and-swap operation fails
// because the reference has changed concurrently.
var ErrReferenceHasChanged = errors.New("reference has changed concurrently")

// Storer is a generic storage of objects, references and any information
// related to a particular repository. The package github.com/go-git/go-git/v6/storage
// contains two implementation a filesystem base implementation (such as `.git`)
// and a memory implementations being ephemeral
type Storer interface {
	storer.EncodedObjectStorer
	storer.ReferenceStorer
	storer.ShallowStorer
	storer.IndexStorer
	config.ConfigStorer
	ModuleStorer
}

// CheckAndRemoveReference uses [storer.ConditionalReferenceRemover] when available.
// Otherwise the comparison and removal are separate: callers must serialize
// writers to prevent a concurrent change between them.
func CheckAndRemoveReference(s storer.ReferenceStorer, old *plumbing.Reference) error {
	if old == nil {
		return plumbing.ErrReferenceNotFound
	}
	if remover, ok := s.(storer.ConditionalReferenceRemover); ok {
		return remover.CheckAndRemoveReference(old)
	}

	current, err := s.Reference(old.Name())
	if err != nil {
		return err
	}
	if *current != *old {
		return ErrReferenceHasChanged
	}
	return s.RemoveReference(old.Name())
}

// ModuleStorer allows interact with the modules' Storers
type ModuleStorer interface {
	// Module returns a Storer representing a submodule, if not exists returns a
	// new empty Storer is returned
	Module(name string) (Storer, error)
}
