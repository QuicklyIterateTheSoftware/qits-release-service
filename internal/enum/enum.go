// Package enum turns the texts the service stores and counts with into the
// values of the document's enums.
package enum

import "log/slog"

// Of is the value of the document's enum that a stored text names. One the
// document lacks is no value, and an answer with it is a 500, not a word the
// document does not have. The log names the word: the 500 cannot.
func Of[E any](parse func(string) (E, error), text string) E {
	e, err := parse(text)
	if err != nil {
		slog.Error("a stored word is not in the API document", "error", err)
	}
	return e
}

// Ptr is Of, nil for nil.
func Ptr[E any](parse func(string) (E, error), text *string) *E {
	if text == nil {
		return nil
	}
	e := Of(parse, *text)
	return &e
}

// Or is what p points to, and the zero value for nil.
func Or[T any](p *T) T {
	if p == nil {
		var none T
		return none
	}
	return *p
}
