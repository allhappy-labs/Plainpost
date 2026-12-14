-- Threads are derived projection rows. Remove historical orphans now, while
-- repository commits remove only captured threads that have no message left.
DELETE FROM node_threads AS thread
WHERE NOT EXISTS (
  SELECT 1
  FROM node_messages AS message
  WHERE message.account_id=thread.account_id
    AND message.thread_id=thread.id
);
