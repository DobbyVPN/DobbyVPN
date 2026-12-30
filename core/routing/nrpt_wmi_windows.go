//go:build windows && (amd64 || arm64)

package routing

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"github.com/go-ole/go-ole"
	u "github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"
)

type nrptClient struct {
	ctx context.Context
	svc *ole.IDispatch
}
type nrptRule struct {
	id, tag, comment string
	names, servers   []string
	version          int32
	encoding         string
	extra            bool
}

var badWMI = errors.New("invalid NRPT provider response")
var getElement = windows.NewLazySystemDLL("oleaut32.dll").NewProc("SafeArrayGetElement")

func withNRPT(ctx context.Context, body func(nrptClient) error) error {
	return withCOM("WbemScripting.SWbemLocator", func(d *ole.IDispatch) error {
		s, err := u.CallMethod(d, "ConnectServer", ".", `root\Microsoft\Windows\DNS`)
		if err != nil {
			return err
		}
		defer s.Clear()
		if s.ToIDispatch() == nil {
			return badWMI
		}
		return body(nrptClient{ctx, s.ToIDispatch()})
	})
}

// Read each copied VARIANT while its dispatch reference is still alive.
func eachNRPT(v *ole.VARIANT, f func(*ole.VARIANT) error) error {
	if v.VT != ole.VT_ARRAY|ole.VT_VARIANT || v.Val == 0 {
		return fmt.Errorf("%w: array type %x", badWMI, uint16(v.VT))
	}
	a := v.ToArray()
	n, err := a.TotalElements(1)
	if err != nil {
		return err
	}
	if n < 0 {
		return badWMI
	}
	for i := int32(0); i < n; i++ {
		var item ole.VARIANT
		hr, _, _ := getElement.Call(uintptr(unsafe.Pointer(a.Array)), uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&item)))
		if int32(hr) < 0 {
			return badWMI
		}
		err = f(&item)
		item.Clear()
		if err != nil {
			return err
		}
	}
	runtime.KeepAlive(v)
	return nil
}
func stringsNRPT(v *ole.VARIANT) ([]string, error) {
	// Effective policy exposes a single namespace as BSTR, stored rules use a SAFEARRAY.
	if v.VT == ole.VT_BSTR {
		return []string{v.ToString()}, nil
	}
	var out []string
	err := eachNRPT(v, func(x *ole.VARIANT) error {
		if x.VT != ole.VT_BSTR {
			return badWMI
		}
		out = append(out, x.ToString())
		return nil
	})
	return out, err
}

func readNRPT(row *ole.IDispatch) (r nrptRule, err error) {
	if row == nil {
		return r, badWMI
	}
	props, err := u.GetProperty(row, "Properties_")
	if err != nil {
		return r, err
	}
	defer props.Clear()
	if props.ToIDispatch() == nil {
		return r, badWMI
	}
	err = comEach(props.ToIDispatch(), func(d *ole.IDispatch) error {
		if d == nil {
			return badWMI
		}
		k, e := u.GetProperty(d, "Name")
		if e != nil {
			return e
		}
		defer k.Clear()
		v, e := u.GetProperty(d, "Value")
		if e != nil {
			return e
		}
		defer v.Clear()
		if v.VT == ole.VT_NULL || v.VT == ole.VT_EMPTY {
			return nil
		}
		switch k.ToString() {
		case "Comment":
			r.comment = v.ToString()
		case "DisplayName":
			r.tag = v.ToString()
		case "Name":
			r.id = v.ToString()
		case "Namespace":
			r.names, e = stringsNRPT(v)
			if e != nil {
				return fmt.Errorf("namespace: %w", e)
			}
		case "NameServers":
			r.servers, e = stringsNRPT(v)
			if e != nil {
				return fmt.Errorf("servers: %w", e)
			}
		case "Version":
			r.version, _ = v.Value().(int32)
		case "NameEncoding":
			r.encoding = v.ToString()
		case "DnsSecEnabled", "DirectAccessEnabled":
			r.extra = r.extra || v.Value() != false
		default:
			r.extra = r.extra || v.VT != ole.VT_BSTR || v.ToString() != ""
		}
		return e
	})
	return r, err
}

func (c nrptClient) invoke(method string, args map[string]any) ([]nrptRule, error) {
	return c.invokeChecked(method, args, nil)
}

func (c nrptClient) invokeChecked(method string, args map[string]any, check func() error) ([]nrptRule, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	name := "PS_DnsClientNrptRule"
	if args["Effective"] == true {
		name = "PS_DnsClientNrptPolicy"
	}
	class, err := u.CallMethod(c.svc, "Get", name)
	if err != nil {
		return nil, err
	}
	defer class.Clear()
	if class.ToIDispatch() == nil {
		return nil, badWMI
	}
	methods, err := u.GetProperty(class.ToIDispatch(), "Methods_")
	if err != nil {
		return nil, err
	}
	defer methods.Clear()
	if methods.ToIDispatch() == nil {
		return nil, badWMI
	}
	m, err := u.CallMethod(methods.ToIDispatch(), "Item", method)
	if err != nil {
		return nil, err
	}
	defer m.Clear()
	if m.ToIDispatch() == nil {
		return nil, badWMI
	}
	in, err := u.GetProperty(m.ToIDispatch(), "InParameters")
	if err != nil {
		return nil, err
	}
	defer in.Clear()
	if in.ToIDispatch() == nil {
		return nil, badWMI
	}
	p, err := u.CallMethod(in.ToIDispatch(), "SpawnInstance_")
	if err != nil {
		return nil, err
	}
	defer p.Clear()
	if p.ToIDispatch() == nil {
		return nil, badWMI
	}
	for k, v := range args {
		a, err := u.PutProperty(p.ToIDispatch(), k, v)
		if err != nil {
			return nil, err
		}
		a.Clear()
	}
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	out, err := u.CallMethod(c.svc, "ExecMethod", name, method, p.ToIDispatch())
	if err != nil {
		return nil, err
	}
	defer out.Clear()
	return nrptOutput(method, out)
}

func nrptOutput(method string, out *ole.VARIANT) ([]nrptRule, error) {
	if out == nil || out.VT != ole.VT_DISPATCH {
		return nil, badWMI
	}
	// SWbem returns VT_DISPATCH with a nil pointer for an empty Get in
	// Windows 11. Remove has no output and requires a separate readback.
	if method == "Get" && out.ToIDispatch() == nil || method == "Remove" {
		return nil, nil
	}
	if out.ToIDispatch() == nil {
		return nil, badWMI
	}
	val, err := u.GetProperty(out.ToIDispatch(), "cmdletOutput")
	if err != nil {
		return nil, err
	}
	defer val.Clear()
	var rows []nrptRule
	add := func(v *ole.VARIANT) error {
		if v.ToIDispatch() == nil {
			return fmt.Errorf("%w: row type %x", badWMI, uint16(v.VT))
		}
		r, e := readNRPT(v.ToIDispatch())
		if e != nil {
			return e
		}
		rows = append(rows, r)
		return nil
	}
	if method == "Add" {
		err = add(val)
	} else {
		err = eachNRPT(val, add)
	}
	if err != nil {
		return nil, fmt.Errorf("read NRPT %s output: %w", method, err)
	}
	return rows, nil
}

// Only transient provider failures during service recovery are retryable.
// A policy conflict, unverified WFP owner or bad journal must stay fenced.
type unavailableDNSProvider struct{ error }

func (e unavailableDNSProvider) Unwrap() error            { return e.error }
func (unavailableDNSProvider) RetryStartupRecovery() bool { return true }

func temporaryNRPTFailure(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return true
	}
	var status *ole.OleError
	if !errors.As(err, &status) {
		return false
	}
	// HRESULT_FROM_WIN32 wraps failures from the service and RPC layers.
	const win32 = 0x80070000
	code := uint32(status.Code())
	// IDispatch can report the provider HRESULT inside EXCEPINFO.
	if code == uint32(windows.DISP_E_EXCEPTION) {
		if detail, ok := status.SubError().(interface{ SCODE() uint32 }); ok {
			code = detail.SCODE()
		}
	}
	switch code {
	case win32 | uint32(windows.RPC_S_SERVER_UNAVAILABLE), win32 | uint32(windows.RPC_S_SERVER_TOO_BUSY),
		win32 | uint32(windows.ERROR_SERVICE_NOT_ACTIVE), uint32(windows.RPC_E_DISCONNECTED),
		uint32(windows.RPC_E_SERVERCALL_RETRYLATER):
		return true
	}
	return false
}
