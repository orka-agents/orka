ALTER TABLE gateway_events ADD COLUMN explicit_replies_only BOOLEAN NOT NULL DEFAULT FALSE CHECK(explicit_replies_only IN (0, 1));

ALTER TABLE gateway_events ADD COLUMN room_link_digest TEXT NOT NULL DEFAULT '';
