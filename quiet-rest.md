# Queued coding messages

Check that two open conversations sharing one queue submit each message once.
A focused test with two mounted conversations observed two submissions for one
message when both became idle. Keep this test case for the queue change.

The storage helpers read and rewrite the whole list. Removing an entry before
sending needs an exclusive claim, recovery on send failure, and a fallback
when storage is unavailable. Preserve newer entries and the sending viewer
when restoring a failed message. Cover both automatic and manual sends.
