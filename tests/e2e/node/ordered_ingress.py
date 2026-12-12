"""Real nginx auth_request from the reader's loopback; no client retry."""
import json
import subprocess
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def start_ingress(root, namespace, nodes, stack, stop):
    templates = Path(__file__).resolve().parents[3] / 'deploy/ordered-ingress'
    def render(name):
        return ((templates/name).read_text().replace('@LOCAL_ID@', nodes[1]['node_id'])
                .replace('@PEER_ID@', nodes[0]['node_id']).replace('@LOCAL_ADDR@', '127.0.0.1:4301')
                .replace('@PEER_ADDR@', '192.0.2.2:4300'))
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
