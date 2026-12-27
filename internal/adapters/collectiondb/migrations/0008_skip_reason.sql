-- A review of a job that ended without segments is skipped, and now says so
-- (review_no_segments). Until now upkeep skipped for that reason only and
-- left error_code empty, so rows without a reason are all of that kind.
-- updated_at is when the review ended and orders the history: it is kept.
UPDATE ai_audio_collection_reviews
   SET error_code = 'review_no_segments'
 WHERE state = 'skipped' AND error_code IS NULL;
