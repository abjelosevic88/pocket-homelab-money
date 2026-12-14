-- Chains share one merchant row (same tax_id) across many branches, so each
-- receipt keeps its own branch address, city and map pin.
ALTER TABLE receipts ADD COLUMN address  TEXT NOT NULL DEFAULT '';
ALTER TABLE receipts ADD COLUMN city     TEXT NOT NULL DEFAULT '';
ALTER TABLE receipts ADD COLUMN lat      REAL;
ALTER TABLE receipts ADD COLUMN lng      REAL;
ALTER TABLE receipts ADD COLUMN geocoded INTEGER NOT NULL DEFAULT 0;
