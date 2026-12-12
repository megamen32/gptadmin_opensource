"""Atomic access receipt checks inside the real ordered/mesh fixture."""
import json
import secrets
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
        self.body = {"level": "custom", "profile_id": "ordered-native-access", "profile_version": 1,
                     "binding_revision": state["access"]["binding_revision"], "confirm": True,
                     "request_key": "ordered-native-" + secrets.token_hex(12)}
        status, self.receipt = self.request(4443, self.path, self.body, "PUT")
        assert status == 200, ("ordered access commit", status, self.receipt.get("error"))
        print("Native ordered access: committed role/profile and receipt once", flush=True)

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
