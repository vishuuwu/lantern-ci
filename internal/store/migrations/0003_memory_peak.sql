-- The runner container's cgroup memory.peak in bytes (0 = unknown) and
-- whether the OOM killer ended it. FinishRunner sets both; the controller
-- learns each repository's memory reservation from recent peaks.
ALTER TABLE runners ADD COLUMN memory_peak INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runners ADD COLUMN oom_killed INTEGER NOT NULL DEFAULT 0;
