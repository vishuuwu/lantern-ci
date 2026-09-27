-- GitHub's job conclusion from JobCompleted ("succeeded", "failed", ...);
-- '' until the completion arrives. FinishRunner leaves it alone.
ALTER TABLE runners ADD COLUMN job_result TEXT NOT NULL DEFAULT '';
