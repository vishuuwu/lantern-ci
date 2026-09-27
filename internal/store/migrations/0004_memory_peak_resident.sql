-- The runner's highest sampled anon+shmem+kernel memory in bytes (0 =
-- unknown). Unlike memory_peak it excludes page cache; the controller learns
-- memory reservations only from this column.
ALTER TABLE runners ADD COLUMN memory_peak_resident INTEGER NOT NULL DEFAULT 0;
