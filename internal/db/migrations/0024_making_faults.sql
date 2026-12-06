-- Whose a failed job's failure is: 'film' when the film itself was found at
-- fault, 'worker' when the worker's own machine was (its working space, its
-- media tools, its limits), NULL when neither is known. A worker's fault is
-- never counted against a film and never refuses a Play.
ALTER TABLE transcode_jobs ADD COLUMN fault text;

-- How many jobs failed on the copy for the film's own reason. Play
-- refuses the copy from the second, and only for a while after the last.
ALTER TABLE copy_failures ADD COLUMN attempts integer NOT NULL DEFAULT 1;
