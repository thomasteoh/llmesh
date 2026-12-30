package admin

import (
	"errors"
	"net/http"
	"time"
)

// portalFieldHeader names the form field a refused form is about, so that the
// page's script can point to it. The message itself is in the page as always.
const portalFieldHeader = "X-Portal-Field"

// fieldError is an error about one field of a form.
type fieldError struct {
	field string
	error
}

func (e fieldError) Unwrap() error { return e.error }

// inField says which field an error is about.
func inField(field string, err error) error {
	if err == nil {
		return nil
	}
	return fieldError{field, err}
}

// atField names the field that the message about to be written is about.
func atField(w http.ResponseWriter, field string) { w.Header().Set(portalFieldHeader, field) }

// atFieldOf is atField for an error that knows its field, and does nothing for
// one that does not.
func atFieldOf(w http.ResponseWriter, err error) {
	var f fieldError
	if errors.As(err, &f) {
		atField(w, f.field)
	}
}

// unseenSecretWindow is how long after making a credential its creator is
// reminded of it when they use the name again.
const unseenSecretWindow = 15 * time.Minute

// unseenSecret explains a name that is taken because the same person has just
// used it. The likely cause is an answer that never arrived: the credential
// exists, its secret was shown to no one, and "already exists" alone does not
// say how to get out of that.
func unseenSecret(created time.Time, remedy string) string {
	if age := time.Since(created); age < 0 || age > unseenSecretWindow {
		return ""
	}
	return " It was created a few minutes ago. If you did not see its secret, " + remedy + "."
}
