#!/usr/bin/env python3
"""Require every pull request to close an issue, and close PRs whose issue is still in triage.

Runs from pr-linked-issue.yaml on pull_request_target. It reads PR metadata through the GitHub API only and never
checks out or executes PR code.

Rules:
  1. A PR must close at least one open issue, using GitHub's linked-issue syntax (for example, `Closes #1234`) or a
     link set in the PR sidebar. GitHub's own parse (closingIssuesReferences) is the source of truth.
  2. If any linked issue in this repository carries the `triage` label or a `triage:*` label, the PR is closed.

Exempt: bot authors, cherry-pick PRs into release-* branches whose source PR is merged, and PRs opened before this
check first landed on the default branch (no retroactive enforcement).
"""

import argparse
import json
import re
import subprocess
import sys
import time

MARKER = "<!-- pr-linked-issue-check -->"
CHERRY_PICK_HEAD = re.compile(r"^cherry-pick-(\d+)-")
WORKFLOW_PATH = ".github/workflows/pr-linked-issue.yaml"

PR_QUERY = """
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      number
      state
      createdAt
      baseRefName
      headRefName
      headRepository { nameWithOwner }
      author { login __typename }
      closingIssuesReferences(first: 100) {
        pageInfo { hasNextPage }
        nodes {
          number
          url
          state
          repository { nameWithOwner }
          labels(first: 100) { nodes { name } }
        }
      }
    }
  }
}
"""

# Outcomes.
EXEMPT = "exempt"
PASS = "pass"
MISSING = "missing"
NOT_OPEN = "not-open"
TRIAGE = "triage"


def is_triage_label(name):
    return name == "triage" or name.startswith("triage:")


def cherry_pick_source(pr, repo):
    """Return the source PR number when the PR looks like a cherry-pick into a release branch, otherwise None.

    Only same-repository branches qualify. Pushing to them requires write access, so a fork contributor can't claim
    the exemption by naming a branch `cherry-pick-<merged PR>-...`.
    """
    if not pr["baseRefName"].startswith("release-"):
        return None
    head_repo = (pr.get("headRepository") or {}).get("nameWithOwner") or ""
    if head_repo.lower() != repo.lower():
        return None
    match = CHERRY_PICK_HEAD.match(pr["headRefName"])
    return int(match.group(1)) if match else None


def evaluate(pr, repo, source_merged=False, enforce_after=None):
    """Decide the outcome for a PR. Pure function: no I/O.

    enforce_after is an ISO-8601 timestamp; PRs created before it are exempt.
    Returns (outcome, issues) where issues are the linked issues relevant to the outcome.
    """
    if enforce_after and pr["createdAt"] < enforce_after:
        return EXEMPT, []
    author = pr.get("author") or {}
    if author.get("__typename") == "Bot" or (author.get("login") or "").endswith("[bot]"):
        return EXEMPT, []
    if cherry_pick_source(pr, repo) is not None and source_merged:
        return EXEMPT, []

    issues = pr["closingIssuesReferences"]["nodes"]
    if not issues:
        return MISSING, []

    in_triage = [
        i
        for i in issues
        if i["repository"]["nameWithOwner"].lower() == repo.lower()
        and any(is_triage_label(label["name"]) for label in i["labels"]["nodes"])
    ]
    if in_triage:
        return TRIAGE, in_triage

    # A backport into a release branch links the original issue, which its main-branch fix usually closed already.
    if not pr["baseRefName"].startswith("release-") and not any(i["state"] == "OPEN" for i in issues):
        return NOT_OPEN, issues
    return PASS, issues


def message(outcome, issues):
    if outcome == MISSING:
        return (
            f"{MARKER}\n"
            "### Linked issue required\n\n"
            "Every pull request must close an issue. Add a line like the following to the PR description, using the "
            "number of the issue that this PR resolves:\n\n"
            "```\nCloses #1234\n```\n\n"
            "You can also use `Fixes` or `Resolves`, or link the issue from the **Development** section of the PR "
            "sidebar. For more information, see [Linking a pull request to an issue]"
            "(https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/"
            "linking-a-pull-request-to-an-issue).\n\n"
            "If no issue exists yet, open one first. This check runs again when you edit the PR description or push "
            "a commit. Linking from the sidebar doesn't rerun it, so edit the description or push afterward."
        )
    if outcome == NOT_OPEN:
        links = "\n".join(f"- {i['url']}" for i in issues)
        return (
            f"{MARKER}\n"
            "### Linked issue is closed\n\n"
            "This PR links only to closed issues:\n\n"
            f"{links}\n\n"
            "Link an open issue that this PR resolves. This check runs again when you edit the PR description or "
            "push a commit."
        )
    if outcome == TRIAGE:
        links = "\n".join(f"- {i['url']}" for i in issues)
        return (
            f"{MARKER}\n"
            "### Linked issue is still in triage\n\n"
            "This PR is closed because the following issue is still in triage:\n\n"
            f"{links}\n\n"
            "Contact a maintainer, either on the issue or in the #kyverno channel on "
            "[Kubernetes Slack](https://slack.k8s.io/), to move the issue out of triage. After the `triage` labels "
            "are removed, reopen this PR to run the check again."
        )
    raise ValueError(f"no message for outcome {outcome}")


# --- GitHub I/O -----------------------------------------------------------------------------------------------------


def gh(*args, input_data=None):
    result = subprocess.run(
        ["gh", *args], input=input_data, capture_output=True, text=True, check=True
    )
    return result.stdout


def fetch_pr(repo, number):
    owner, name = repo.split("/", 1)
    out = gh(
        "api", "graphql",
        "-f", f"query={PR_QUERY}",
        "-F", f"owner={owner}",
        "-F", f"name={name}",
        "-F", f"number={number}",
    )
    pr = json.loads(out)["data"]["repository"]["pullRequest"]
    if pr["closingIssuesReferences"]["pageInfo"]["hasNextPage"]:
        # Fail closed rather than evaluate a partial list that could hide a triage issue.
        raise RuntimeError(f"PR #{number} links more than 100 issues; reduce the number of linked issues.")
    return pr


def is_merged(repo, number):
    try:
        return json.loads(gh("api", f"repos/{repo}/pulls/{number}")).get("merged") is True
    except subprocess.CalledProcessError:
        return False


def enforcement_start(repo):
    """Commit date of the first default-branch commit that added this check's workflow, or None if absent."""
    out = gh(
        "api", "--paginate", f"repos/{repo}/commits?path={WORKFLOW_PATH}&per_page=100",
        "--jq", ".[].commit.committer.date",
    )
    dates = [line for line in out.split() if line]
    return min(dates) if dates else None


def sticky_comment_ids(repo, number):
    out = gh(
        "api", "--paginate", f"repos/{repo}/issues/{number}/comments",
        "--jq", f'.[] | select(.user.login == "github-actions[bot]") '
        f'| select(.body | startswith("{MARKER}")) | .id',
    )
    return [line for line in out.split() if line]


def upsert_comment(repo, number, body):
    ids = sticky_comment_ids(repo, number)
    payload = json.dumps({"body": body})
    if ids:
        gh("api", "-X", "PATCH", f"repos/{repo}/issues/comments/{ids[0]}", "--input", "-", input_data=payload)
        # Overlapping runs can each post a comment; keep only the one just updated.
        for extra in ids[1:]:
            gh("api", "-X", "DELETE", f"repos/{repo}/issues/comments/{extra}")
    else:
        gh("api", "-X", "POST", f"repos/{repo}/issues/{number}/comments", "--input", "-", input_data=payload)


def delete_comments(repo, number):
    for comment_id in sticky_comment_ids(repo, number):
        gh("api", "-X", "DELETE", f"repos/{repo}/issues/comments/{comment_id}")


def close_pr(repo, number):
    gh("api", "-X", "PATCH", f"repos/{repo}/pulls/{number}", "-f", "state=closed")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", required=True, help="owner/name")
    parser.add_argument("--pr", required=True, type=int)
    parser.add_argument("--retries", type=int, default=3, help="re-reads when no linked issue is found yet")
    parser.add_argument("--retry-delay", type=float, default=5.0)
    args = parser.parse_args(argv)

    pr = fetch_pr(args.repo, args.pr)
    if pr["state"] != "OPEN":
        print(f"PR #{args.pr} is {pr['state']}; nothing to do.")
        return 0

    enforce_after = enforcement_start(args.repo)
    source = cherry_pick_source(pr, args.repo)
    source_merged = source is not None and is_merged(args.repo, source)

    outcome, issues = evaluate(pr, args.repo, source_merged, enforce_after)
    # GitHub parses the PR description asynchronously, so a just-edited body can briefly show no linked issue.
    for _ in range(args.retries):
        if outcome != MISSING:
            break
        time.sleep(args.retry_delay)
        pr = fetch_pr(args.repo, args.pr)
        outcome, issues = evaluate(pr, args.repo, source_merged, enforce_after)

    print(f"PR #{args.pr}: {outcome}" + "".join(f"\n  {i['url']}" for i in issues))

    if outcome in (EXEMPT, PASS):
        delete_comments(args.repo, args.pr)
        return 0

    upsert_comment(args.repo, args.pr, message(outcome, issues))
    if outcome == TRIAGE:
        close_pr(args.repo, args.pr)
        print(f"::error::Closed PR #{args.pr}: linked issue is still in triage.")
    elif outcome == MISSING:
        print(f"::error::PR #{args.pr} does not close an issue. Add `Closes #<issue>` to the description.")
    else:
        print(f"::error::PR #{args.pr} links only to closed issues.")
    return 1


if __name__ == "__main__":
    sys.exit(main())
