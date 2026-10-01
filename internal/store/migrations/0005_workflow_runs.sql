-- scaleset.JobMessageBase.WorkflowRunID, captured from JobStarted (0 = no
-- job yet); keys the workflow_runs cache below.
ALTER TABLE runners ADD COLUMN workflow_run_id INTEGER NOT NULL DEFAULT 0;

-- Cache of GitHub workflow run metadata (GET /repos/{o}/{r}/actions/runs/{id}),
-- keyed by (repo, run_id): the commit, branch, PR and status context a
-- scaleset job message does not carry. fetched is when this row was last
-- refreshed; a non-terminal run (status != 'completed') is re-fetched, a
-- terminal one never needs to be.
CREATE TABLE workflow_runs (
    repo           TEXT    NOT NULL REFERENCES repositories(name) ON DELETE CASCADE,
    run_id         INTEGER NOT NULL,
    head_sha       TEXT    NOT NULL DEFAULT '',
    head_branch    TEXT    NOT NULL DEFAULT '',
    pr_number      INTEGER NOT NULL DEFAULT 0,
    pr_title       TEXT    NOT NULL DEFAULT '',
    pr_url         TEXT    NOT NULL DEFAULT '',
    commit_message TEXT    NOT NULL DEFAULT '',
    event          TEXT    NOT NULL DEFAULT '',
    display_title  TEXT    NOT NULL DEFAULT '',
    html_url       TEXT    NOT NULL DEFAULT '',
    status         TEXT    NOT NULL DEFAULT '',
    conclusion     TEXT    NOT NULL DEFAULT '',
    fetched        INTEGER NOT NULL,
    PRIMARY KEY (repo, run_id)
);
