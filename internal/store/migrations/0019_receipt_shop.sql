-- A receipt booked from its QR code alone, which the tax office never sends,
-- can be named by hand: the shop and a line on what was bought.
ALTER TABLE receipts ADD COLUMN shop_name TEXT NOT NULL DEFAULT '';
ALTER TABLE receipts ADD COLUMN shop_note TEXT NOT NULL DEFAULT '';
