import contextlib
import importlib.util
import io
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch
import urllib.error

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from demo import APIError, Client


class ClientBoundaryTests(unittest.TestCase):
    def test_token_not_in_url_or_error(self):
        client = Client("http://127.0.0.1:18080", "dummy-secret-for-client-test")
        class Failure:
            def open(self, request, timeout):
                assert "dummy-secret" not in request.full_url
                assert request.get_header("Authorization") == "Bearer dummy-secret-for-client-test"
                raise urllib.error.HTTPError(request.full_url, 503, "dummy-secret-for-client-test", {}, io.BytesIO(b"secret response"))
        client.opener = Failure()
        with self.assertRaisesRegex(APIError, "^HTTP 503: request rejected$"):
            client.request("GET", "/api/v1/tasks")

    def test_real_profile_requires_explicit_choice(self):
        client = Client(token="test-only")
        responses = {"/api/v1/datasets": [{"id": "dataset"}], "/api/v1/profiles": [{"id": "profile", "name": "real", "enabled": True, "source_kind": "real"}]}
        with patch.object(client, "request", side_effect=lambda method, path: responses[path]):
            with self.assertRaisesRegex(APIError, "--allow-real"):
                client.catalog("real")
            self.assertEqual(client.catalog("real", allow_real=True)[1]["id"], "profile")

    def test_http_problem_code_available_without_echoing_details(self):
        client = Client(token="test-only")
        payload = json.dumps({"code": "evidence_insufficient", "detail": "private detail"}).encode()
        failure = urllib.error.HTTPError(client.base, 422, "rejected", {}, io.BytesIO(payload))
        with patch.object(client.opener, "open", side_effect=failure):
            with self.assertRaises(APIError) as caught:
                client.request("POST", "/api/v2/attempts/a/grade-runs")
        self.assertEqual((caught.exception.status, caught.exception.code), (422, "evidence_insufficient"))
        self.assertEqual(str(caught.exception), "HTTP 422: request rejected")

    def test_reject_url_credentials_and_query(self):
        for url in ("http://token@localhost", "http://localhost?token=x", "file:///etc/passwd"):
            with self.assertRaises(APIError):
                Client(url, "test-only")


if __name__ == "__main__":
    unittest.main()
