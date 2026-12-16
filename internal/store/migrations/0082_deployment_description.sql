-- Previous writers used '' for both unset and empty. Preserve their null response.
ALTER TABLE deployments ADD COLUMN description_explicitly_empty boolean NOT NULL DEFAULT false;
