import importlib.util
from pathlib import Path
import unittest
from unittest import mock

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


def pr(
    issues=(), login="someone", typename="User", base="main", head="fix/thing", head_repo="someone/kyverno", title="fix"
):
    return {
        "number": 1,
        "title": title,
        "state": "OPEN",
        "createdAt": "2026-12-15T00:00:00Z",
        "baseRefName": base,
        "headRefName": head,
        "headRepository": {"nameWithOwner": head_repo},
        "author": {"login": login, "__typename": typename},
        "closingIssuesReferences": {"pageInfo": {"hasNextPage": False}, "nodes": list(issues)},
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

    def test_backport_may_link_closed_issue(self):
        p = pr([issue(1, state="CLOSED")], base="release-1.19", head="backport-fix")
        self.assertEqual(check.evaluate(p, REPO)[0], check.PASS)

    def test_backport_still_closed_for_triage_issue(self):
        p = pr([issue(1, ["triage"], state="CLOSED")], base="release-1.19")
        self.assertEqual(check.evaluate(p, REPO)[0], check.TRIAGE)

    def test_one_open_issue_is_enough(self):
        self.assertEqual(check.evaluate(pr([issue(1, state="CLOSED"), issue(2)]), REPO)[0], check.PASS)

    def test_bots_are_exempt(self):
        self.assertEqual(check.evaluate(pr(login="dependabot[bot]", typename="Bot"), REPO)[0], check.EXEMPT)
        self.assertEqual(check.evaluate(pr(login="renovate[bot]"), REPO)[0], check.EXEMPT)

    def test_merged_cherry_pick_into_release_is_exempt(self):
        p = pr(base="release-1.19", head="cherry-pick-18979-release-1.19", head_repo=REPO)
        self.assertEqual(check.cherry_pick_source(p, REPO), 18979)
        self.assertEqual(check.evaluate(p, REPO, source_merged=True)[0], check.EXEMPT)

    def test_cherry_pick_branch_from_fork_is_checked(self):
        p = pr(base="release-1.19", head="cherry-pick-18979-release-1.19")
        self.assertIsNone(check.cherry_pick_source(p, REPO))
        # The fork's branch name isn't trusted, so main() never looks up 18979 or sets source_merged.
        self.assertEqual(check.backport_sources(p, REPO), [])
        self.assertEqual(check.evaluate(p, REPO)[0], check.MISSING)

    def test_cherry_pick_of_unmerged_source_is_checked(self):
        p = pr(base="release-1.19", head="cherry-pick-18979-release-1.19", head_repo=REPO)
        self.assertEqual(check.evaluate(p, REPO, source_merged=False)[0], check.MISSING)

    def test_cherry_pick_branch_into_main_is_checked(self):
        p = pr(base="main", head="cherry-pick-18979-release-1.19", head_repo=REPO)
        self.assertIsNone(check.cherry_pick_source(p, REPO))
        self.assertEqual(check.evaluate(p, REPO, source_merged=True)[0], check.MISSING)

    def test_backport_sources_from_title(self):
        p = pr(base="release-1.20", title="fix(webhook): backport thing (Cherry-pick #18652, #19261)")
        self.assertEqual(check.backport_sources(p, REPO), [18652, 19261])

    def test_backport_sources_combine_branch_and_title_without_duplicates(self):
        p = pr(
            base="release-1.19", head="cherry-pick-9-release-1.19", head_repo=REPO, title="fix: thing (#9) (backport #10)"
        )
        self.assertEqual(check.backport_sources(p, REPO), [9, 10])

    def test_backport_sources_ignore_non_release_base(self):
        self.assertEqual(check.backport_sources(pr(title="fix: thing (Cherry-pick #9)"), REPO), [])

    def test_backport_sources_require_explicit_marker(self):
        for title in ("fix: thing (#9)", "fix: picky thing for #9", "fix: backfill port mapping for #9"):
            self.assertEqual(check.backport_sources(pr(base="release-1.20", title=title), REPO), [], title)
        for title in (
            "fix: thing (Cherry-pick #9)",
            "fix: thing (cherry pick #9)",
            "[cherry-pick release-1.20] fix: thing (#9)",
            "fix(webhook): backport thing to release-1.20 (#9)",
            "fix: thing (Backported from #9)",
        ):
            self.assertEqual(check.backport_sources(pr(base="release-1.20", title=title), REPO), [9], title)

    def test_backport_sources_ignore_self_and_cross_repo_refs(self):
        p = pr(base="release-1.20", title="backport: #1 and kyverno/website#2356 and foo#7")
        self.assertEqual(check.backport_sources(p, REPO), [])

    def test_backport_sources_are_capped(self):
        title = "backport " + " ".join(f"#{n}" for n in range(100, 120))
        p = pr(base="release-1.20", title=title)
        self.assertEqual(len(check.backport_sources(p, REPO)), check.MAX_BACKPORT_SOURCES)

    def test_fork_backport_with_merged_source_is_exempt(self):
        p = pr(base="release-1.20", title="fix: thing (Cherry-pick #19261)")
        self.assertEqual(check.evaluate(p, REPO, source_merged=True)[0], check.EXEMPT)

    def test_fork_backport_with_merged_source_skips_triage(self):
        p = pr([issue(1, ["triage:critical-review"], state="CLOSED")], base="release-1.19", title="fix (backport #19261)")
        self.assertEqual(check.evaluate(p, REPO, source_merged=True)[0], check.EXEMPT)

    def test_fork_backport_without_merged_source_is_checked(self):
        p = pr(base="release-1.20", title="fix: thing (Cherry-pick #19261)")
        self.assertEqual(check.evaluate(p, REPO, source_merged=False)[0], check.MISSING)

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


class MainTest(unittest.TestCase):
    """Run main() with every GitHub call mocked, to pin down which API actions each outcome takes."""

    def run_main(self, prs, merged=False, enforce_after=None, upsert_error=None):
        mocks = {
            "fetch_pr": mock.Mock(side_effect=list(prs)),
            "is_merged_into": mock.Mock(side_effect=list(merged))
            if isinstance(merged, list)
            else mock.Mock(return_value=merged),
            "enforcement_start": mock.Mock(return_value=enforce_after),
            "upsert_comment": mock.Mock(side_effect=upsert_error),
            "delete_comments": mock.Mock(),
            "close_pr": mock.Mock(),
        }
        with mock.patch.multiple(check, **mocks), mock.patch.object(check.time, "sleep") as sleep:
            try:
                rc = check.main(["--repo", REPO, "--pr", "1", "--retries", "2"])
            except Exception as err:  # surfaced to the test
                rc = err
        mocks["sleep"] = sleep
        return rc, mocks

    def test_triage_comments_then_closes(self):
        rc, m = self.run_main([pr([issue(7, ["triage"])])])
        self.assertEqual(rc, 1)
        self.assertIn("https://github.com/kyverno/kyverno/issues/7", m["upsert_comment"].call_args.args[2])
        m["close_pr"].assert_called_once_with(REPO, 1)
        m["delete_comments"].assert_not_called()

    def test_missing_retries_and_does_not_close(self):
        rc, m = self.run_main([pr(), pr(), pr()])
        self.assertEqual(rc, 1)
        self.assertEqual(m["fetch_pr"].call_count, 3)
        self.assertEqual(m["sleep"].call_count, 2)
        m["upsert_comment"].assert_called_once()
        m["close_pr"].assert_not_called()

    def test_retry_picks_up_late_link(self):
        rc, m = self.run_main([pr(), pr([issue(1)])])
        self.assertEqual(rc, 0)
        m["delete_comments"].assert_called_once_with(REPO, 1)
        m["upsert_comment"].assert_not_called()

    def test_not_open_comments_without_closing(self):
        rc, m = self.run_main([pr([issue(1, state="CLOSED")])])
        self.assertEqual(rc, 1)
        m["upsert_comment"].assert_called_once()
        m["close_pr"].assert_not_called()

    def test_pass_and_exempt_remove_comment(self):
        cases = (
            ([pr([issue(1)])], {}),
            ([pr(login="dependabot[bot]", typename="Bot")], {}),
            ([pr([issue(1, ["triage"])])], {"enforce_after": "2027-01-01T00:00:00Z"}),
            (
                [pr(base="release-1.19", head="cherry-pick-9-release-1.19", head_repo=REPO)],
                {"merged": True},
            ),
            ([pr(base="release-1.20", title="fix: thing (Cherry-pick #9)")], {"merged": True}),
        )
        for prs, kwargs in cases:
            rc, m = self.run_main(prs, **kwargs)
            self.assertEqual(rc, 0)
            m["delete_comments"].assert_called_once_with(REPO, 1)
            m["upsert_comment"].assert_not_called()
            m["close_pr"].assert_not_called()

    def test_backport_source_must_be_merged_into_default_branch(self):
        rc, m = self.run_main([pr(base="release-1.20", title="fix (Cherry-pick #9, #10)")] * 3)
        self.assertEqual(rc, 1)
        self.assertEqual(
            [c.args for c in m["is_merged_into"].call_args_list], [(REPO, 9, "main"), (REPO, 10, "main")]
        )
        m["upsert_comment"].assert_called_once()

    def test_any_merged_source_exempts_backport(self):
        triage_issue = issue(7, ["triage:critical-review"], state="CLOSED")
        rc, m = self.run_main(
            [pr([triage_issue], base="release-1.20", title="fix (Cherry-pick #9, #10)")], merged=[False, True]
        )
        self.assertEqual(rc, 0)
        self.assertEqual([c.args[1] for c in m["is_merged_into"].call_args_list], [9, 10])
        m["delete_comments"].assert_called_once_with(REPO, 1)
        m["upsert_comment"].assert_not_called()
        m["close_pr"].assert_not_called()

    def test_non_release_pr_skips_source_lookup(self):
        rc, m = self.run_main([pr([issue(1)], title="fix (Cherry-pick #9)")])
        self.assertEqual(rc, 0)
        m["is_merged_into"].assert_not_called()

    def test_closed_pr_is_left_alone(self):
        closed = pr([issue(1, ["triage"])])
        closed["state"] = "CLOSED"
        rc, m = self.run_main([closed])
        self.assertEqual(rc, 0)
        for name in ("upsert_comment", "delete_comments", "close_pr"):
            m[name].assert_not_called()

    def test_comment_failure_propagates_before_close(self):
        rc, m = self.run_main([pr([issue(1, ["triage"])])], upsert_error=RuntimeError("403"))
        self.assertIsInstance(rc, RuntimeError)
        m["close_pr"].assert_not_called()


class UpsertTest(unittest.TestCase):
    def test_updates_first_and_deletes_duplicates(self):
        with mock.patch.object(check, "sticky_comment_ids", return_value=["11", "12", "13"]), mock.patch.object(
            check, "gh"
        ) as gh:
            check.upsert_comment(REPO, 1, "body")
        calls = [c.args[:3] for c in gh.call_args_list]
        self.assertEqual(
            calls,
            [
                ("api", "-X", "PATCH"),
                ("api", "-X", "DELETE"),
                ("api", "-X", "DELETE"),
            ],
        )
        self.assertIn("comments/11", gh.call_args_list[0].args[3])
        self.assertEqual([c.args[3].rsplit("/", 1)[1] for c in gh.call_args_list[1:]], ["12", "13"])

    def test_posts_when_no_comment_exists(self):
        with mock.patch.object(check, "sticky_comment_ids", return_value=[]), mock.patch.object(check, "gh") as gh:
            check.upsert_comment(REPO, 1, "body")
        gh.assert_called_once()
        self.assertEqual(gh.call_args.args[:4], ("api", "-X", "POST", f"repos/{REPO}/issues/1/comments"))


class IsMergedIntoTest(unittest.TestCase):
    def test_requires_merge_into_named_branch(self):
        cases = (
            ({"merged": True, "base": {"ref": "main"}}, True),
            ({"merged": True, "base": {"ref": "release-1.20"}}, False),
            ({"merged": False, "base": {"ref": "main"}}, False),
        )
        for data, want in cases:
            with mock.patch.object(check, "gh", return_value=check.json.dumps(data)):
                self.assertIs(check.is_merged_into(REPO, 9, "main"), want)

    def test_unknown_pr_is_not_merged(self):
        err = check.subprocess.CalledProcessError(1, ["gh"])
        with mock.patch.object(check, "gh", side_effect=err):
            self.assertFalse(check.is_merged_into(REPO, 9, "main"))


class FetchTest(unittest.TestCase):
    def test_truncated_linked_issues_fail_closed(self):
        data = pr([issue(1)])
        data["closingIssuesReferences"]["pageInfo"]["hasNextPage"] = True
        payload = check.json.dumps({"data": {"repository": {"pullRequest": data}}})
        with mock.patch.object(check, "gh", return_value=payload):
            with self.assertRaises(RuntimeError):
                check.fetch_pr(REPO, 1)


if __name__ == "__main__":
    unittest.main()
