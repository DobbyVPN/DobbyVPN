"""Diagnostic build only. Copy the pinned dependency without modifying the module cache."""
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2] / "core"
MODULE = "github.com/xtls/xray-core"
EXPECTED = "247b1512b2c868f7766a7f40dca88ab69ce248ddc5a58bd9ae57d06deaa01c56"


def prepare(out):
    dep = json.loads(subprocess.check_output(
        ["go", "mod", "download", "-json", MODULE], cwd=ROOT))
    source = Path(dep["Dir"]) / "transport/internet/websocket/dialer.go"
    raw = source.read_bytes()
    if hashlib.sha256(raw).hexdigest() != EXPECTED:
        raise ValueError("unexpected Xray WebSocket dialer revision")
    text = raw.decode().replace('import (', '''import (
        stdtls "crypto/tls"
        "net/http/httptrace"
        "sync/atomic"
        "github.com/xtls/xray-core/common/session"
    ''', 1)
    marker = 'conn, resp, err := dialer.DialContext(ctx, uri, header)'
    if text.count(marker) != 1:
        raise ValueError("unexpected WebSocket call site")
    text = text.replace('dialer := &websocket.Dialer{', '''
    var tcp, tlsStart, tlsDone atomic.Int64
    var resumed atomic.Bool
    start := time.Now()
    dialer := &websocket.Dialer{''', 1)
    text = text.replace('// TLS and apply the handshake', '''
        tcp.Store(time.Since(start).Microseconds()+1)
        tlsStart.Store(time.Since(start).Microseconds()+1)''', 1)
    text = text.replace('if err := cn.WebsocketHandshakeContext(ctx); err != nil {', '''
        handshakeErr := cn.WebsocketHandshakeContext(ctx)
        tlsDone.Store(time.Since(start).Microseconds()+1)
        resumed.Store(cn.ConnectionState().DidResume)
        if err := handshakeErr; err != nil {''', 1)
    text = text.replace(marker, '''
    inboundPort := 0
    if in := session.InboundFromContext(ctx); in != nil {
        inboundPort = int(in.Source.Port)
    }
    trace := &httptrace.ClientTrace{
        GotConn: func(_ httptrace.GotConnInfo) { tcp.CompareAndSwap(0, time.Since(start).Microseconds()+1) },
        TLSHandshakeStart: func(){ tlsStart.Store(time.Since(start).Microseconds()+1) },
        TLSHandshakeDone: func(cs stdtls.ConnectionState, _ error) {
            tlsDone.Store(time.Since(start).Microseconds()+1)
            resumed.Store(cs.DidResume)
        },
    }
    conn, resp, err := dialer.DialContext(httptrace.WithClientTrace(ctx, trace), uri, header)
    elapsed := time.Since(start).Microseconds()
    if timingBudget.Add(1) <= 512 {
        errors.LogInfo(ctx, "ws_timing inbound_port=", inboundPort, " start_ms=", start.UnixMilli(),
            " got_conn_us=", tcp.Load()-1, " tls_start_us=", tlsStart.Load()-1,
            " tls_done_us=", tlsDone.Load()-1, " dial_end_us=", elapsed,
            " resumed=", resumed.Load(), " success=", err == nil)
    }
    ''') + '\nvar timingBudget atomic.Uint64\n'
    out.mkdir(parents=True, exist_ok=True)
    local = out / "xray"
    shutil.copytree(dep["Dir"], local, copy_function=shutil.copyfile)
    target = local / source.relative_to(dep["Dir"])
    target.write_bytes(text.encode())
    mod = out / "timed.mod"
    shutil.copyfile(ROOT / "go.mod", mod)
    shutil.copyfile(ROOT / "go.sum", mod.with_suffix(".sum"))
    subprocess.run(["go", "mod", "edit", f"-replace={MODULE}={local.as_posix()}", str(mod)],
                   cwd=ROOT, check=True)
    print(mod.as_posix())


if __name__ == "__main__":
    prepare(Path(sys.argv[1]).resolve())
