-- Migration: Add etag column to parsed_files table
-- Description: Remembers the HTTP ETag of each parsed file so unchanged PDFs are not downloaded again

ALTER TABLE parsed_files ADD COLUMN IF NOT EXISTS etag TEXT NOT NULL DEFAULT '';
