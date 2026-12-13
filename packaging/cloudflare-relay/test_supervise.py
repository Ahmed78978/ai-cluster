import contextlib
import io
import json
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, call, patch
from urllib.error import HTTPError

import supervise


def error(code, body=b""):
    return HTTPError("http://unused.invalid", code, "mock", {}, io.BytesIO(body))


class SupervisorTests(unittest.TestCase):
    def test_only_accept_workers_dev_host(self):
        expected = "https://cluster.example.workers.dev"
        self.assertEqual(supervise.worker_origin(expected + "/"), expected)
        for bad in (
            "http://cluster.example.workers.dev",
            "https://cluster.example.workers.dev.attacker.invalid",
            "https://user@cluster.example.workers.dev",
            expected + "/redirect",
            expected + ":443",
            expected + "?",
        ):
            with self.subTest(bad=bad), self.assertRaises(supervise.InvalidConfiguration):
                supervise.worker_origin(bad)

    def test_log_parser_keeps_only_bare_quick_tunnel_origins(self):
        self.assertEqual(
            supervise.announce_origin("INF | https://good-tunnel.trycloudflare.com  |"),
            "https://good-tunnel.trycloudflare.com",
        )
        for bad in (
            "https://good.trycloudflare.com.attacker.invalid",
            "https://good.trycloudflare.com/private",
            "https://bad.tenant.trycloudflare.com",
            "http://good.trycloudflare.com",
            "https://good.trycloudflare.com:443",
        ):
            with self.subTest(bad=bad):
                self.assertIsNone(supervise.announce_origin(bad))

    def test_probe_has_no_secret_and_checks_relay_response(self):
        opener = MagicMock()
        opener.open.side_effect = error(401, supervise.PROBE_REPLY)
        self.assertTrue(supervise.probe_unauthorized(opener, "https://good.trycloudflare.com"))
        request = opener.open.call_args.args[0]
        self.assertEqual(request.full_url, "https://good.trycloudflare.com/v1/worker/relay-probe")
        self.assertIsNone(request.get_header("Authorization"))
        opener.open.side_effect = error(401, b"wrong service")
        self.assertFalse(supervise.probe_unauthorized(opener, "https://good.trycloudflare.com"))

    def test_publish_only_updates_own_endpoint_and_uses_worker_key(self):
        opener = MagicMock()
        opener.open.return_value.__enter__.return_value.status = 204
        endpoint = "https://cluster.example.workers.dev"
        origin = "https://good.trycloudflare.com"
        self.assertTrue(supervise.publish(opener, endpoint, "test-management-key", origin))
        request = opener.open.call_args.args[0]
        self.assertEqual(request.get_method(), "PUT")
        self.assertEqual(request.full_url, endpoint + "/_aicluster/origin")
        self.assertEqual(request.get_header("Authorization"), "Bearer test-management-key")
        self.assertEqual(json.loads(request.data), {"origin": origin})
        self.assertIsNone(supervise.NoRedirect().redirect_request(request, None, 302, "", {}, "https://other.invalid"))
        opener.open.side_effect = error(429)
        self.assertFalse(supervise.publish(opener, endpoint, "test-management-key", origin))
        opener.open.side_effect = error(401)
        with self.assertRaisesRegex(supervise.InvalidConfiguration, "HTTP 401"):
            supervise.publish(opener, endpoint, "test-management-key", origin)

    def test_tunnel_restart_only_starts_and_stops_owned_processes(self):
        relay, first, second = MagicMock(), MagicMock(), MagicMock()
        relay.poll.return_value = None
        first.poll.return_value = 1
        second.poll.return_value = None
        args = SimpleNamespace(
            worker="https://cluster.example.workers.dev",
            aicluster=Path("aicluster.exe"),
            cloudflared=Path("cloudflared.exe"),
            token_file=Path("relay.key"),
            origin_key_file=Path("origin.key"),
        )
        with (
            patch.object(supervise, "read_credentials", return_value="test-management-key"),
            patch.object(supervise, "ensure_port_available"),
            patch.object(supervise, "child_process", side_effect=[relay, first, second]) as start,
            patch.object(supervise, "stop_child") as stop,
            patch.object(supervise, "wait_probe"),
            patch.object(supervise, "capture_announcement"),
            patch.object(supervise, "wait_announcement", side_effect=["https://first.trycloudflare.com", KeyboardInterrupt]),
            patch.object(supervise, "publish_with_retry") as publish,
            patch.object(supervise.time, "sleep"),
            contextlib.redirect_stdout(io.StringIO()),
            contextlib.redirect_stderr(io.StringIO()),
        ):
            with self.assertRaises(KeyboardInterrupt):
                supervise.supervise(args)
        self.assertEqual(start.call_args_list[0], call([
            "aicluster.exe", "relay", "--listen", "127.0.0.1:7445", "--token-file", "relay.key",
            "--log-file", "relay-server.log",
        ]))
        for start_call in start.call_args_list[1:]:
            self.assertEqual(start_call.args[0][0], "cloudflared.exe")
            self.assertIn("http2", start_call.args[0])
            self.assertIn("http://127.0.0.1:7445", start_call.args[0])
        publish.assert_called_once_with(args.worker, "test-management-key", "https://first.trycloudflare.com", relay, first)
        self.assertEqual(stop.call_args_list, [call(first), call(second), call(relay)])


if __name__ == "__main__":
    unittest.main()
