package main

// Only the disposable tunnel may be adjusted to reproduce the tie.
func safeTie(original, uplink uint32) bool {
	return original == 5 && (uplink == 5 || uplink == 10)
}

func competes(candidate, original, tied uint32) bool {
	return candidate > 0 && (candidate <= original || candidate <= tied)
}
