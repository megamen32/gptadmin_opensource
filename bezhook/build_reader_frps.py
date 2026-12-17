"""Build the isolated reader relay without modifying the Go module cache."""
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


def independent_handshakes(data):
    if hashlib.sha256(data).hexdigest() != 'e42e054f3eff426ec1528ecc4cd5df125f99d6d8ceeeb87aeb2c528a708f915b':
        raise SystemExit('Unexpected FRP service source')
    # Keep the existing per-connection goroutine and deadline, but run the
    # initial transport check inside that goroutine instead of the accept loop.
    text = data.decode()
    start = text.index('\t\tif !internal {', text.index('func (svr *Service) HandleListener('))
    end = text.index('\t\t// Start a new goroutine', start)
    body = text.index('\t\t\tif lo.FromPtr(svr.cfg.Transport.TCPMux)', end)
    check = text[start:end].replace('continue', 'return')
    return (text[:start] + '\t\t// Bez Hands: initialize each reader independently.\n'
            '\t\tgo func(ctx context.Context, c net.Conn) {\n\t\t\tvar err error\n'
            + check + '\t\t\tfrpConn := c\n' + text[body:])


def gate_http_readers(data):
    if hashlib.sha256(data).hexdigest() != '37ea97621ba42cd6a5686b6fd0d64b7491cb9ca83477efffa6a25df499f56a91':
        raise SystemExit('Unexpected FRP HTTP proxy source')
    text = data.decode().replace('"io"\n', '"io"\n\t"fmt"\n\t"time"\n\t"maps"\n\n\tplugin "github.com/fatedier/frp/pkg/plugin/server"\n', 1)
    text = text.replace('\txl := pxy.xl\n\trAddr, errRet :=', '''\txl := pxy.xl
\tvar readerDeadline time.Time
\tuser := pxy.GetUserInfo()
\tif user.Metas["reader_name"] != "" {
\t\tuser.Metas = maps.Clone(user.Metas)
\t\tdelete(user.Metas, "reader_expires")
\t\tcontent, gateErr := pxy.GetResourceController().PluginManager.NewUserConn(&plugin.NewUserConnContent{
\t\t\tUser: user, ProxyName: pxy.GetName(), ProxyType: pxy.GetConfigurer().GetBaseConfig().Type, RemoteAddr: remoteAddr,
\t\t})
\t\tif gateErr != nil || content == nil {
\t\t\treturn nil, fmt.Errorf("reader authorization failed: %v", gateErr)
\t\t}
\t\texpires := content.User.Metas["reader_expires"]
\t\treaderDeadline, gateErr = time.Parse(time.RFC3339Nano, expires)
\t\tif gateErr != nil || !strings.HasSuffix(expires, "Z") || !readerDeadline.After(time.Now()) {
\t\t\treturn nil, fmt.Errorf("reader authorization has no live UTC deadline")
\t\t}
\t}
\trAddr, errRet :=''')
    text = text.replace('\tvar rwc io.ReadWriteCloser = tmpConn', '''\tif !readerDeadline.IsZero() {
\t\tif !readerDeadline.After(time.Now()) {
\t\t\ttmpConn.Close()
\t\t\treturn nil, fmt.Errorf("reader authorization expired")
\t\t}
\t\tconn := tmpConn
\t\ttmpConn = &readerDeadlineConn{Conn: conn, timer: time.AfterFunc(time.Until(readerDeadline), func() { conn.Close() })}
\t}
\tvar rwc io.ReadWriteCloser = tmpConn''')
    return text + '''
type readerDeadlineConn struct {
\tnet.Conn
\ttimer *time.Timer
}

func (c *readerDeadlineConn) Close() error {
\tc.timer.Stop()
\treturn c.Conn.Close()
}
'''


def build(output):
    root = Path(__file__).resolve().parent
    module = json.loads(subprocess.check_output(
        ['go', 'mod', 'download', '-json', 'github.com/fatedier/frp@v0.64.0'], cwd=root))
    if module['Version'] != 'v0.64.0' or module.get('Sum') != 'h1:R9DAZ2J270cPCGBYCwCCYFxn+53hf5tl1J/eBdxCCmQ=':
        raise SystemExit('Review the reader changes before changing FRP versions')
    src = Path(module['Dir'])
    control = src / 'server' / 'control.go'
    data = control.read_bytes()
    if hashlib.sha256(data).hexdigest() != '4b2df12e8aef62715a4178122d67c9d32a484464ec284a3920f467b45ce1313f':
        raise SystemExit('Unexpected FRP control source')
    # Stock FRPS requests a replacement even with poolCount=0. Neither an
    # initial spare nor a replacement may sit idle behind the WebSocket edge.
    text = data.decode().replace('poolCount := loginMsg.PoolCount', 'poolCount := 0 // Bez Hands: on demand only')
    text = text.replace('// When we get a work connection from pool, replace it with a new one.\n'
                        '\t_ = ctl.msgDispatcher.Send(&msg.ReqWorkConn{})', '// Bez Hands: no idle replacement.')
    with tempfile.TemporaryDirectory() as tmp:
        # The Go module cache is immutable. Build a disposable private copy.
        work = shutil.copytree(src, Path(tmp) / 'frp')
        modified = work / 'server' / 'control.go'
        modified.chmod(0o600)
        modified.write_text(text)
        service = work / 'server' / 'service.go'
        formatted = subprocess.check_output(['gofmt'], input=independent_handshakes(service.read_bytes()).encode())
        service.chmod(0o600)
        service.write_bytes(formatted)
        http = work / 'server' / 'proxy' / 'http.go'
        formatted = subprocess.check_output(['gofmt'], input=gate_http_readers(http.read_bytes()).encode())
        http.chmod(0o600)
        http.write_bytes(formatted)
        subprocess.run(['go', 'build', '-mod=readonly', '-trimpath', '-buildvcs=false',
                        '-o', str(output), './cmd/frps'], cwd=work, check=True)


if __name__ == '__main__':
    build(Path(sys.argv[1]).absolute())
