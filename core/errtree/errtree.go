// Package errtree classifies an error by walking every joined or wrapped
// cause. It exists so failure policies share one nil/empty-join contract
// instead of hand-rolling unwrap recursion.
package errtree

// All reports whether err contains at least one terminal error and pred is
// true for every terminal error.
//
// A nil child of a multi-error is ignored. A multi-error with no non-nil
// children has no terminal error, so All reports false even beside a matching
// sibling. A node whose Unwrap() error returns nil is terminal: pred is
// called on that node, so its Is/As behavior is preserved.
func All(err error, pred func(error) bool) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		found := false
		for _, child := range children {
			if child == nil {
				continue
			}
			found = true
			if !All(child, pred) {
				return false
			}
		}
		return found
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if child := wrapped.Unwrap(); child != nil {
			return All(child, pred)
		}
	}
	return pred(err)
}

// Any reports whether pred is true for any non-nil node in err, including
// joined and wrapping nodes, visited in preorder. It stops at the first match.
//
// A nil child is ignored. A nil root or a multi-error with no non-nil children
// reports false. Callers that classify information carried by a wrapper, such
// as *fs.PathError's path or a domain error's code, must use Any rather than
// All.
func Any(err error, pred func(error) bool) bool {
	if err == nil {
		return false
	}
	if pred(err) {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if child != nil && Any(child, pred) {
				return true
			}
		}
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if child := wrapped.Unwrap(); child != nil {
			return Any(child, pred)
		}
	}
	return false
}
