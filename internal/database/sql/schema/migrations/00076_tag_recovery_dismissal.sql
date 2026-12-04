-- +goose Up
-- an operator can keep a floor-recovered demotion demoted: the stamp withdraws the recovery prompt and
-- removes the row from the automatic promotion worklist until promotion, acceptance or a restore consumes
-- it; operator demotions never carry it because they are outside the automatic worklist already
ALTER TABLE tag ADD COLUMN kept_demoted_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE tag DROP COLUMN IF EXISTS kept_demoted_at;
