package dnscache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
)

// lookupStaticHost reads the hosts file at path and returns matching address
// records. A missing file or an unmatched name is a miss, not an error.
func lookupStaticHost(ctx context.Context, path, host string) ([]net.IPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read static hosts: %w", err)
	}
	defer func() { _ = file.Close() }()
	return scanStaticHosts(ctx, file, host)
}

func scanStaticHosts(ctx context.Context, reader io.Reader, host string) ([]net.IPAddr, error) {
	host = NormalizeHost(host)
	scanner := bufio.NewScanner(reader)
	var addresses []net.IPAddr
	seen := make(map[string]struct{})
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := scanner.Text()
		if comment := strings.IndexByte(line, '#'); comment >= 0 {
			line = line[:comment]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		ip, err := netip.ParseAddr(fields[0])
		if err != nil {
			continue
		}
		matched := false
		for _, name := range fields[1:] {
			if NormalizeHost(name) == host {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		address := net.IPAddr{IP: net.IP(ip.AsSlice()), Zone: ip.Zone()}
		key := address.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		addresses = append(addresses, address)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read static hosts: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return addresses, nil
}
