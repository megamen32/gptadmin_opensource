"""Atomic access receipt checks inside the real ordered/mesh fixture."""
import json
import secrets
import time
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import Request, urlopen


class AtomicAccess:
    def __init__(self, token, context):
        self.token, self.context = token, context
        self.client = None
        self.receipt = None

    def request(self, port, path, body=None, method=None, extra=None):
        headers = {"Authorization": "Bearer " + self.token, "Content-Type": "application/json"}
        headers.update(extra or {})
        request = Request(f"https://localhost:{port}" + path, method=method, headers=headers,
                          data=None if body is None else json.dumps(body).encode())
        try:
            response = urlopen(request, context=self.context, timeout=10)
        except HTTPError as error:
            response = error
        with response:
            return response.status, json.load(response)

    def prepare(self):
        status, _ = self.request(4443, "/admin/api/access-profiles/ordered-native-access",
            {"name": "Ordered native access", "instruction_set_id": "default", "access_mode": "full",
             "approval_mode": "bounded_autonomous", "allowed_targets": ["shell:b"], "allowed_tools": ["system_inspect"]},
            "PUT", {"If-Match": "*"})
        assert status == 200, ("ordered profile", status)
        status, issued = self.request(4443, "/admin/api/mcp/issue-token",
            {"client_id": "ordered-access-fixture", "role": "client", "access_mode": "full", "ttl_days": 1})
        assert status == 200, ("ordered credential", status)
        self.client = issued["token_id"]
        self.path = "/admin/api/client-access/" + self.client
        status, state = self.request(4443, self.path)
        assert status == 200, ("ordered access", status)
        for _ in range(80):
            status, via_reader = self.request(4445, self.path)
            if status != 404:
                break
            time.sleep(.25)
        assert status == 200 and via_reader["capabilities"]["atomic_access"], (
            "reader-first ingress must reach the ordered writer", status, via_reader.get("capabilities"))
        self.body = {"level": "custom", "profile_id": "ordered-native-access", "profile_version": 1,
                     "binding_revision": state["access"]["binding_revision"], "confirm": True,
                     "request_key": "ordered-native-" + secrets.token_hex(12)}
        stale = dict(self.body, profile_version=2, request_key=secrets.token_hex(16))
        status, failure = self.request(4445, self.path, stale, 'PUT')
        assert status == 412 and failure['error'] == 'profile_changed'
        status, self.receipt = self.request(4445, self.path, self.body, "PUT")
        assert status == 200, ("ordered access commit", status, self.receipt.get("error"))
        print("Native ordered access: committed role/profile and receipt once", flush=True)

    def browser(self, password):
        from playwright.sync_api import sync_playwright, expect
        status, _ = self.request(4444, '/admin/api/access-profiles/owner-superuser', dict(
            name='Owner', instruction_set_id='default', access_mode='full', approval_mode='bounded_autonomous',
            allowed_targets=['*'], allowed_tools=['*']), 'PUT', {'If-Match': '*'})
        assert status == 200, ('owner profile', status)
        status, issued = self.request(4444, '/admin/api/mcp/issue-token', dict(
            client_id='browser-fixture', role='client', access_mode='full', ttl_days=1))
        assert status == 200
        client = issued['token_id']
        path = '/admin/api/client-access/' + client
        old = self.request(4444, path)[1]['access']
        for _ in range(100):
            if any(row['id'] == client for row in self.request(4445, '/admin/api/clients?view=connections')[1]['clients']):
                break
            time.sleep(.25)
        else:
            raise AssertionError('browser client replication')
        origin = 'https://localhost:4445'
        with sync_playwright() as pw:
            browser = pw.chromium.launch(args=['--disable-gpu', '--disable-dev-shm-usage', '--disable-crash-reporter', '--no-zygote', '--single-process'])
            page = browser.new_page(ignore_https_errors=True)
            page.set_default_timeout(12000)
            login = page.goto(origin + '/admin/login')
            assert login.status == 200
            page.locator('input[name=password]').fill(password)
            page.locator('button[type=submit]').click()
            page.goto(origin + '/admin/index.html#clients?client=' + client)
            owner = page.locator('input[type=radio][value=owner]')
            with page.expect_response(lambda res: res.url == origin + path and res.request.method == 'PUT') as saved:
                owner.click()
            assert saved.value.status == 200, saved.value.status
            current = self.request(4444, path)[1]['access']
            assert current['role'] == 'owner' and current['binding_revision'] == old['binding_revision'] + 1
            page.reload()
            expect(owner).to_be_checked()
            browser.close()
        delete = '/admin/api/clients/' + client
        body = dict(binding_revision=old['binding_revision'], confirm=True, request_key=secrets.token_hex(16))
        assert self.request(4445, delete, body, 'DELETE')[0] == 412
        body.update(binding_revision=current['binding_revision'], request_key=secrets.token_hex(16))
        assert self.request(4445, delete, body, 'DELETE', {'Authorization': 'Bearer invalid'})[0] in (401, 403)
        assert self.request(4444, path)[1]['access'] == current
        status, receipt = self.request(4445, delete, body, 'DELETE')
        assert status == 200 and self.request(4444, path)[1]['access']['state'] == 'revoked'
        assert self.request(4445, path + '?request_key=' + body['request_key'])[1]['operation_id'] == receipt['operation_id']
        print('Reader browser save, writer readback, reload, stale/unauthorized denial and conditional revoke verified', flush=True)

    def writer_down(self):
        body = dict(binding_revision=self.receipt['access']['binding_revision'], confirm=True, request_key=secrets.token_hex(16))
        assert self.request(4445, '/admin/api/clients/' + self.client, body, 'DELETE')[0] == 503
        print('Unavailable writer: reader refused mutation', flush=True)

    def verify(self, port=4445):
        status, receipt = self.request(port, self.path + "?" + urlencode({"request_key": self.body["request_key"]}))
        if status in (404, 503):
            return False
        assert status == 200, ("ordered receipt read", port, status)
        assert receipt["operation_id"] == self.receipt["operation_id"]
        assert receipt["access"] == self.receipt["access"] == receipt["current_access"]
        return True

    def retry_on_promoted_writer(self):
        # This is an explicit idempotency acceptance test in the isolated
        # fixture, not an automatic retry of any real user's unknown mutation.
        status, receipt = self.request(4443, self.path, self.body, "PUT")
        assert status == 200 and receipt["replayed"], ("ordered receipt replay", status)
        assert receipt["operation_id"] == self.receipt["operation_id"] and receipt["access"] == self.receipt["access"]
        print("Native ordered access: promoted writer returns the same committed operation without advancing its revision", flush=True)
