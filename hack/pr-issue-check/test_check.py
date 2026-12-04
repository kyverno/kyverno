import importlib.util
from pathlib import Path
import unittest

SPEC = importlib.util.spec_from_file_location("check", Path(__file__).with_name("check.py"))
check = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check)

REPO = "kyverno/kyverno"


def issue(number, labels=(), state="OPEN", repo=REPO):
    return {
        "number": number,
        "url": f"https://github.com/{repo}/issues/{number}",
        "state": state,
        "repository": {"nameWithOwner": repo},
        "labels": {"nodes": [{"name": n} for n in labels]},
    }


def pr(issues=(), login="someone", typename="User", base="main", head="fix/thing"):
    return {
        "number": 1,
        "state": "OPEN",
        "createdAt": "2026-12-15T00:00:00Z",
        "baseRefName": base,
        "headRefName": head,
        "author": {"login": login, "__typename": typename},
        "closingIssuesReferences": {"nodes": list(issues)},
    }


class EvaluateTest(unittest.TestCase):
    def test_no_linked_issue_is_missing(self):
        self.assertEqual(check.evaluate(pr(), REPO)[0], check.MISSING)

    def test_open_accepted_issue_passes(self):
        self.assertEqual(check.evaluate(pr([issue(1, ["bug"])]), REPO)[0], check.PASS)

    def test_triage_label_closes(self):
        outcome, issues = check.evaluate(pr([issue(1, ["bug", "triage"])]), REPO)
        self.assertEqual(outcome, check.TRIAGE)
        self.assertEqual([i["number"] for i in issues], [1])

    def test_triage_prefixed_label_closes(self):
        self.assertEqual(check.evaluate(pr([issue(1, ["triage:needs-repro"])]), REPO)[0], check.TRIAGE)

    def test_similar_label_is_not_triage(self):
        self.assertEqual(check.evaluate(pr([issue(1, ["triaged", "needs-triage"])]), REPO)[0], check.PASS)

    def test_any_issue_in_triage_closes(self):
        outcome, issues = check.evaluate(pr([issue(1), issue(2, ["triage"])]), REPO)
        self.assertEqual(outcome, check.TRIAGE)
        self.assertEqual([i["number"] for i in issues], [2])

    def test_cross_repo_issue_counts_as_link_but_not_triage(self):
        other = issue(5, ["triage"], repo="kyverno/website")
        self.assertEqual(check.evaluate(pr([other]), REPO)[0], check.PASS)

    def test_repo_comparison_ignores_case(self):
        self.assertEqual(
            check.evaluate(pr([issue(1, ["triage"], repo="Kyverno/Kyverno")]), REPO)[0], check.TRIAGE
        )

    def test_only_closed_issues_fail(self):
        self.assertEqual(check.evaluate(pr([issue(1, state="CLOSED")]), REPO)[0], check.NOT_OPEN)

    def test_one_open_issue_is_enough(self):
        self.assertEqual(check.evaluate(pr([issue(1, state="CLOSED"), issue(2)]), REPO)[0], check.PASS)

    def test_bots_are_exempt(self):
        self.assertEqual(check.evaluate(pr(login="dependabot[bot]", typename="Bot"), REPO)[0], check.EXEMPT)
        self.assertEqual(check.evaluate(pr(login="renovate[bot]"), REPO)[0], check.EXEMPT)

    def test_merged_cherry_pick_into_release_is_exempt(self):
        p = pr(base="release-1.19", head="cherry-pick-18979-release-1.19")
        self.assertEqual(check.cherry_pick_source(p), 18979)
        self.assertEqual(check.evaluate(p, REPO, source_merged=True)[0], check.EXEMPT)

    def test_cherry_pick_of_unmerged_source_is_checked(self):
        p = pr(base="release-1.19", head="cherry-pick-18979-release-1.19")
        self.assertEqual(check.evaluate(p, REPO, source_merged=False)[0], check.MISSING)

    def test_cherry_pick_branch_into_main_is_checked(self):
        p = pr(base="main", head="cherry-pick-18979-release-1.19")
        self.assertIsNone(check.cherry_pick_source(p))
        self.assertEqual(check.evaluate(p, REPO, source_merged=True)[0], check.MISSING)

    def test_prs_opened_before_enforcement_are_exempt(self):
        p = pr([issue(1, ["triage"])])
        self.assertEqual(check.evaluate(p, REPO, enforce_after="2026-12-20T00:00:00Z")[0], check.EXEMPT)
        self.assertEqual(check.evaluate(p, REPO, enforce_after="2026-12-10T00:00:00Z")[0], check.TRIAGE)

    def test_missing_author_is_checked(self):
        p = pr()
        p["author"] = None
        self.assertEqual(check.evaluate(p, REPO)[0], check.MISSING)


class MessageTest(unittest.TestCase):
    def test_messages_carry_marker_and_full_urls(self):
        issues = [issue(42, ["triage"])]
        for outcome in (check.MISSING, check.NOT_OPEN, check.TRIAGE):
            body = check.message(outcome, issues)
            self.assertTrue(body.startswith(check.MARKER))
        self.assertIn("https://github.com/kyverno/kyverno/issues/42", check.message(check.TRIAGE, issues))
        self.assertIn("Contact a maintainer", check.message(check.TRIAGE, issues))
        self.assertIn("Closes #1234", check.message(check.MISSING, []))


if __name__ == "__main__":
    unittest.main()
