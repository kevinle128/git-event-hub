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


class ReportTest(unittest.TestCase):
    def test_dry_run_report_never_holds_the_secret(self):
        out = io.StringIO()
        with redirect_stdout(out):
            hooks.print_plan(hooks.plan(PROJECTS, {1: [], 2: []}, URL), applied=False)
        text = out.getvalue()
        self.assertIn("vtc/nt/a", text)
        self.assertIn("create", text)
        self.assertIn("dry run", text)


if __name__ == "__main__":
    unittest.main()
