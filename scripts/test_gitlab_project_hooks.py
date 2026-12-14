"""Unit tests for the planning logic of gitlab-project-hooks.py.

Run: python3 -m unittest scripts/test_gitlab_project_hooks.py
"""
import importlib.util
import io
import os
import unittest
from contextlib import redirect_stdout

_spec = importlib.util.spec_from_file_location(
    "gitlab_project_hooks", os.path.join(os.path.dirname(__file__), "gitlab-project-hooks.py")
)
hooks = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(hooks)

URL = "https://hub.example.test/git-event-hub/hooks/gitlab"
GOOD = {
    "id": 7, "url": URL, "merge_requests_events": True, "pipeline_events": True,
    "note_events": True, "push_events": False, "enable_ssl_verification": True,
}
PROJECTS = [{"id": 1, "path_with_namespace": "vtc/nt/a"}, {"id": 2, "path_with_namespace": "vtc/nt/sub/b"}]


class PlanTest(unittest.TestCase):
    def test_creates_a_hook_for_a_project_without_one(self):
        plan = hooks.plan(PROJECTS, {1: [], 2: []}, URL)
        self.assertEqual([a.action for a in plan], ["create", "create"])
        self.assertEqual([a.project_id for a in plan], [1, 2])

    def test_leaves_a_matching_hook_alone(self):
        plan = hooks.plan(PROJECTS, {1: [GOOD], 2: []}, URL)
        self.assertEqual([a.action for a in plan], ["none", "create"])

    def test_updates_a_hook_with_wrong_events(self):
        bad = dict(GOOD, note_events=False, push_events=True)
        plan = hooks.plan(PROJECTS[:1], {1: [bad]}, URL)
        self.assertEqual(plan[0].action, "update")
        self.assertEqual(plan[0].hook_id, 7)

    def test_ignores_hooks_of_other_urls(self):
        other = dict(GOOD, id=9, url="https://other.test/hook")
        plan = hooks.plan(PROJECTS[:1], {1: [other]}, URL)
        self.assertEqual(plan[0].action, "create")

    def test_rotating_the_secret_updates_a_matching_hook(self):
        plan = hooks.plan(PROJECTS[:1], {1: [GOOD]}, URL, rotate_secret=True)
        self.assertEqual(plan[0].action, "update")

    def test_second_run_after_apply_changes_nothing(self):
        first = hooks.plan(PROJECTS, {1: [], 2: []}, URL)
        applied = {a.project_id: [dict(GOOD, id=100 + a.project_id)] for a in first}
        second = hooks.plan(PROJECTS, applied, URL)
        self.assertEqual({a.action for a in second}, {"none"})

    def test_payload_has_the_events_and_the_secret_token(self):
        body = hooks.payload(URL, "tok")
        self.assertEqual(body["token"], "tok")
        self.assertTrue(body["merge_requests_events"] and body["pipeline_events"] and body["note_events"])
        self.assertFalse(body["push_events"])
        self.assertTrue(body["enable_ssl_verification"])


class FakeGitLab:
    """Stands in for the GitLab client: two pages of projects, no hooks."""

    calls = []

    def __init__(self, base, token):
        self.token = token

    def call(self, method, path, body=None):
        FakeGitLab.calls.append((method, path, body))
        if path.startswith("/groups/"):
            page = int(path.rsplit("page=", 1)[1])
            items = [PROJECTS[page - 1]]
            return items, {"X-Next-Page": "2" if page == 1 else ""}
        if method == "GET":
            return [], {}
        return {}, {}

    pages = hooks.GitLab.pages


class MainTest(unittest.TestCase):
    TOKEN, SECRET = "glpat-admin-value", "hook-secret-value"

    def setUp(self):
        FakeGitLab.calls = []
        self._orig = hooks.GitLab
        hooks.GitLab = FakeGitLab
        os.environ["T_TOKEN"], os.environ["T_SECRET"] = self.TOKEN, self.SECRET

    def tearDown(self):
        hooks.GitLab = self._orig
        os.environ.pop("T_TOKEN", None)
        os.environ.pop("T_SECRET", None)

    def run_main(self, *extra):
        argv = ["--gitlab-url", "https://gl.test", "--group", "vtc/nt", "--hook-url", URL,
                "--token-env", "T_TOKEN", "--secret-env", "T_SECRET", *extra]
        out = io.StringIO()
        with redirect_stdout(out):
            hooks.main(argv)
        return out.getvalue()

    def test_dry_run_writes_nothing_and_never_prints_secrets(self):
        text = self.run_main()
        self.assertEqual({m for m, _, _ in FakeGitLab.calls}, {"GET"})
        self.assertIn("vtc/nt/a", text)
        self.assertIn("vtc/nt/sub/b", text)
        self.assertIn("dry run", text)
        self.assertNotIn(self.TOKEN, text)
        self.assertNotIn(self.SECRET, text)

    def test_lists_only_projects_owned_by_the_group(self):
        self.run_main()
        group_calls = [p for _, p, _ in FakeGitLab.calls if p.startswith("/groups/")]
        self.assertTrue(group_calls[0].startswith("/groups/vtc%2Fnt/projects?"))
        self.assertTrue(all("with_shared=false" in p for p in group_calls))
        self.assertEqual(len(group_calls), 2)

    def test_apply_creates_hooks_and_never_prints_secrets(self):
        text = self.run_main("--apply")
        posts = [(p, b) for m, p, b in FakeGitLab.calls if m == "POST"]
        self.assertEqual([p for p, _ in posts], ["/projects/1/hooks", "/projects/2/hooks"])
        self.assertEqual(posts[0][1]["token"], self.SECRET)
        self.assertNotIn(self.TOKEN, text)
        self.assertNotIn(self.SECRET, text)

    def test_secret_is_trimmed(self):
        os.environ["T_SECRET"] = self.SECRET + "\n"
        self.run_main("--apply")
        posts = [b for m, _, b in FakeGitLab.calls if m == "POST"]
        self.assertEqual(posts[0]["token"], self.SECRET)

    def test_rejects_a_comma_separated_secret(self):
        os.environ["T_SECRET"] = "old-secret,new-secret"
        with self.assertRaises(SystemExit) as cm:
            self.run_main("--apply")
        self.assertNotIn("old-secret", str(cm.exception))
        self.assertEqual(FakeGitLab.calls, [])


class HTTPErrorTest(unittest.TestCase):
    def test_error_message_does_not_echo_the_body(self):
        import urllib.error
        from unittest import mock

        err = urllib.error.HTTPError("https://gl.test", 403, "Forbidden", {}, io.BytesIO(b"secret-echo"))
        with mock.patch.object(hooks.urllib.request, "urlopen", side_effect=err):
            with self.assertRaises(SystemExit) as cm:
                hooks.GitLab("https://gl.test", "glpat-admin-value").call("GET", "/projects/1/hooks")
        msg = str(cm.exception)
        self.assertIn("403", msg)
        self.assertNotIn("secret-echo", msg)
        self.assertNotIn("glpat-admin-value", msg)


if __name__ == "__main__":
    unittest.main()
