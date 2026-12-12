UPDATE request_channel SET released_block=1
 WHERE json_extract(record,'$.author')='owner'
   AND EXISTS (
     SELECT 1 FROM acp_turns t
      WHERE t.request_id=request_channel.request_id
        AND t.participant=json_extract(request_channel.record,'$.recipient')
        AND t.blocked=1
        AND t.unblocked_at=json_extract(request_channel.record,'$.created_at')
   );
PRAGMA user_version=11;
