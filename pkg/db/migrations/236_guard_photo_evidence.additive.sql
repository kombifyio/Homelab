-- Cleared on every replacing backup observation. Existing rows have no proof.
ALTER TABLE guard_posture_states ADD COLUMN IF NOT EXISTS backup_photo_evidence jsonb;
