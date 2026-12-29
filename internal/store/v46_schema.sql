-- Schema v46: v0.8.1 unified monotonic short_id counter across work_requests
-- and coordinator request_cards (extending request_numbers without collisions).
CREATE TABLE request_numbers (
 short_id INTEGER PRIMARY KEY AUTOINCREMENT,
 request_id TEXT REFERENCES work_requests(id),
 card_id TEXT REFERENCES request_cards(id),
 CHECK((request_id IS NOT NULL AND card_id IS NULL) OR (request_id IS NULL AND card_id IS NOT NULL))
);
CREATE UNIQUE INDEX request_numbers_request_id_idx
 ON request_numbers(request_id) WHERE request_id IS NOT NULL;
CREATE UNIQUE INDEX request_numbers_card_id_idx
 ON request_numbers(card_id) WHERE card_id IS NOT NULL;
