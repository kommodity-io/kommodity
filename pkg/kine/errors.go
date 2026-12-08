package kine

import "errors"

var (
	// ErrUndecodableStoredObject is returned when a stored object can't be
	// decoded as JSON to read its metadata.
	ErrUndecodableStoredObject = errors.New("stored object is not decodable JSON")
	// ErrStoredObjectWithoutNamespace is returned when a stored namespaced
	// object has no metadata.namespace.
	ErrStoredObjectWithoutNamespace = errors.New("stored object has no namespace")
	// ErrKeyMigrationConflict is returned when an object keeps changing while
	// it is moved to its namespace-scoped key.
	ErrKeyMigrationConflict = errors.New("object kept changing while migrating its storage key")
	// ErrMigrationLockLost is returned when the storage key migration can no
	// longer prove it holds the lock shared by every replica.
	ErrMigrationLockLost = errors.New("lost the storage key migration lock")
)
