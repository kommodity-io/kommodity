package webhookcert

import "errors"

// ErrDataMissingFromSecret is returned when the serving-cert Secret exists
// but lacks its certificate or key data.
var ErrDataMissingFromSecret = errors.New("expected data missing from secret")
