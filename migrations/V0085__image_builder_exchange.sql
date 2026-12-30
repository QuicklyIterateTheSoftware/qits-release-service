-- qits-5760: exchanging_since is since when the container of a node's image builder is being
-- requested anew: from right before the exchange until it has an address again. An image
-- build waits for it that long, up to a limit, and then builds without it.
--
-- The previous binary does not name the column. It leaves a time there that it did not
-- clear, so builds do not wait for the next exchange, as before.
set local lock_timeout = '5s';

alter table release_image_builder add column exchanging_since timestamptz;
