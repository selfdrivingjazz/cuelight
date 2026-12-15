-- +cuelight Up
ALTER TABLE nodes
    ADD COLUMN gallery_mode boolean NOT NULL DEFAULT false,
    ADD COLUMN ui_scale text NOT NULL DEFAULT 'auto' CHECK (ui_scale IN ('auto', 'compact', 'normal', 'large', 'extra-large')),
    ADD COLUMN screen_preferences_revision bigint NOT NULL DEFAULT 0;

ALTER TABLE media
    ADD COLUMN credit text NOT NULL DEFAULT '',
    ADD COLUMN source text NOT NULL DEFAULT '';

-- +cuelight Down
ALTER TABLE media DROP COLUMN source, DROP COLUMN credit;
ALTER TABLE nodes DROP COLUMN screen_preferences_revision, DROP COLUMN ui_scale, DROP COLUMN gallery_mode;
