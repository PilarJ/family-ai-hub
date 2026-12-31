-- min-compatible: 1
-- Search also finds the beginning of a word and typos. Both compare the words of
-- a record as written (normalised, not stemmed), which only the application can
-- compute. NULL means not computed: the search then reads the text itself and
-- the migration command fills the column in (db.Migrate).
-- There is no dictionary shared between records on purpose: nothing about one
-- person's notes can reach the search of another.
-- min-compatible 1: an older binary neither reads nor writes the columns.
ALTER TABLE memories ADD COLUMN words text;
ALTER TABLE tasks ADD COLUMN words text;

-- An older binary changes or erases a text without touching the words. Words of
-- the previous text must not stay behind.
CREATE FUNCTION memories_forget_words() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.words := NULL;
  RETURN NEW;
END $$;
CREATE TRIGGER memories_words BEFORE UPDATE OF text ON memories FOR EACH ROW
  WHEN (NEW.text IS DISTINCT FROM OLD.text AND NEW.words IS NOT DISTINCT FROM OLD.words)
  EXECUTE FUNCTION memories_forget_words();
