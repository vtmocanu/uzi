-- +goose Up
ALTER TABLE runs ADD COLUMN provider_choice text;
ALTER TABLE runs ADD CONSTRAINT runs_provider_choice_check CHECK (
    provider_choice IS NULL
    OR (provider_choice = 'none' AND model_provider_id IS NULL)
    OR (provider_choice = 'named' AND model_provider_id IS NOT NULL AND model_provider_key_mode IS NOT DISTINCT FROM 'user_key')
) NOT VALID;

-- +goose Down
ALTER TABLE runs DROP COLUMN provider_choice;
