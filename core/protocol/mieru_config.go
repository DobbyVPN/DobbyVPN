package protocol

// MieruConfig is the immutable, hook-free payload accepted from one profile.
type MieruConfig struct {
	Server    string
	Port      uint16
	Username  string
	Password  string
	Transport string
}
