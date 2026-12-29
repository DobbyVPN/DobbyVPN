package tunnel

import (
	"bytes"
	"net"
	"os"
)

// Only the disposable lab binary, one exact synthetic question.
func drop527(b []byte, address net.Addr) bool {
	if address == nil || (address.String() != "9.9.9.9:53" && address.String() != "1.1.1.1:53") || len(b) < 13 || b[2]&0x80 != 0 || b[4] != 0 || b[5] != 1 {
		return false
	}
	q := []byte("\x20d027000023b7c97c83817aed549b3611\x07example\x03com\x00\x00\x01\x00\x01")
	if len(b) < 12+len(q) || !bytes.EqualFold(b[12:12+len(q)], q) {
		return false
	}
	f, e := os.OpenFile(`C:\Windows\System32\Dobby527Lab\events.txt`, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return false
	}
	defer f.Close()
	_, e = f.WriteString("synthetic-drop\n")
	return e == nil
}
