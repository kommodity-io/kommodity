package kine

import "errors"

var (
	// ErrUndecodableStoredObject is returned when a stored object can't be
	// decoded as JSON to read its metadata.
	ErrUndecodableStoredObject = errors.New("stored object is not decodable JSON")
	// ErrStoredObjectWithoutNamespace is returned when a stored namespaced
	// object has no metadata.namespace.
	ErrStoredObjectWithoutNamespace = errors.New("stored object has no namespace")
)
