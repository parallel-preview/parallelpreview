-- What someone opening a box is really waiting for, kept in the row because the freeze or the thaw may run on another control task.
--   freeze_stage: how far the freeze holding the box (freezing_until) is.
--     saving: its persistent folders are being saved and the box still runs. Whoever needs the box calls the freeze off instead of waiting for it.
--     called_off: someone did; the box is theirs once the save has stopped and the hold is released.
--     '': the machine's memory is being saved, or a freeze that is not called off (stopping the box, credits used up): it goes on to its end.
--   thaw_moving: the thaw holding the box (thaw_claimed_until) is copying its saved state to another host.
ALTER TABLE boxes ADD COLUMN IF NOT EXISTS freeze_stage TEXT NOT NULL DEFAULT '';
ALTER TABLE boxes ADD COLUMN IF NOT EXISTS thaw_moving BOOLEAN NOT NULL DEFAULT false;
