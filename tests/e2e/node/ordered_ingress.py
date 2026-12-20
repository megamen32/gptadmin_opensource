"""Real nginx auth_request from the reader's loopback; no client retry."""
import json
import subprocess
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen


MEMBER = '    @MEMBER_ID@ @MEMBER_ADDR@;\n'


def render_map(template, members, local_addr):
    """One map line per signed roster member; every origin is operator-approved."""
    lines = ''.join(f'    {node_id} {addr};\n' for node_id, addr in members)
    assert lines and MEMBER in template, 'render the roster through the member line'
    return template.replace(MEMBER, lines).replace('@LOCAL_ADDR@', local_addr)


def start_ingress(root, namespace, nodes, stack, stop):
    templates = Path(__file__).resolve().parents[3] / 'deploy/ordered-ingress'
    members = [(nodes[1]['node_id'], '127.0.0.1:4301'), (nodes[0]['node_id'], '192.0.2.2:4300')]
    def render(name):
        text = (templates/name).read_text().replace('@LOCAL_ADDR@', '127.0.0.1:4301')
        return render_map(text, members, '127.0.0.1:4301') if name == 'map.conf.in' else text
    config = root / 'writer.conf'
    config.write_text(f'''pid {root}/writer.pid;
events {{ worker_connections 64; }}
http {{
  {render('map.conf.in')}
  log_format route '$upstream_addr $uri $status';
  access_log {root}/writer.log route;
  server {{
    listen 192.0.2.3:4447;
    {render('server.conf.in')}
    location / {{
      {render('location.conf')}
    }}
  }}
}}''')
    subprocess.run(namespace + ['nginx', '-t', '-c', str(config)], check=True)
    process = subprocess.Popen(namespace + ['nginx', '-c', str(config), '-g', 'daemon off;'])
    stack.callback(stop, process)


def routed(path, token, body=None):
    req = Request('http://192.0.2.3:4447' + path, None if body is None else json.dumps(body).encode(),
                  headers={'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json',
                           'Accept': 'application/json, text/event-stream'})
    try:
        with urlopen(req, timeout=6) as response:
            return response.status, json.load(response)
    except HTTPError as exc:
        return exc.code, None
