-- V8 claims consumed every outstanding coordinator wake at once. Finishing
-- one card while another was in review did not wake the coordinator again.
WITH exhausted AS MATERIALIZED (
 SELECT a.request_id FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id
 WHERE a.participant='coordinator' AND a.wake=a.consumed
 AND (a.phase='idle' OR (a.phase='running' AND a.handed_off=2))
 AND json_extract(r.record,'$.state')='in_progress'
 AND EXISTS (SELECT 1 FROM request_cards c WHERE c.request_id=r.id AND json_extract(c.record,'$.state')='done')
 AND EXISTS (SELECT 1 FROM request_cards c WHERE c.request_id=r.id AND json_extract(c.record,'$.state')='review')
),
-- The immutable receipt was appended in the same write transaction as the
-- transition/message. Rowid orders commits across tables, even if the clock
-- moved backwards. Move receipts contain the resulting card, not the actor.
receipts AS MATERIALIZED (
 SELECT m.rowid AS seq, e.request_id, m.path, json_extract(m.body,'$.id') AS id,
        json_extract(m.body,'$.version') AS version, json_extract(m.body,'$.state') AS state
 FROM mutation_receipts m JOIN exhausted e ON e.request_id=json_extract(m.body,'$.request_id')
 WHERE m.method='ACP' AND m.path IN ('move','add-card','message')
),
moves AS MATERIALIZED (
 SELECT t.request_id,t.card_id,json_extract(t.record,'$.to') AS state,
        json_extract(t.record,'$.author') AS author,json_extract(t.record,'$.version') AS version,m.seq
 FROM request_transitions t JOIN exhausted e ON e.request_id=t.request_id
 LEFT JOIN receipts m ON m.path='move' AND m.request_id=t.request_id AND m.id=t.card_id
 AND m.version=json_extract(t.record,'$.version') AND m.state=json_extract(t.record,'$.to')
),
messages AS MATERIALIZED (
 SELECT c.request_id,json_extract(c.record,'$.author') AS author,json_extract(c.record,'$.recipient') AS recipient,m.seq
 FROM request_channel c JOIN exhausted e ON e.request_id=c.request_id
 LEFT JOIN receipts m ON m.path='message' AND m.request_id=c.request_id AND m.id=c.id
),
handoffs AS MATERIALIZED (
 SELECT request_id,recipient,seq FROM messages WHERE author='coordinator'
 UNION ALL
 SELECT request_id,card_id,seq FROM moves WHERE author='coordinator' AND state IN ('planned','development')
 UNION ALL
 SELECT request_id,id,seq FROM receipts WHERE path='add-card'
),
completion AS (
 SELECT m.request_id,max(m.seq) AS seq FROM moves m JOIN request_cards c
 ON c.request_id=m.request_id AND c.id=m.card_id AND json_extract(c.record,'$.version')=m.version
 WHERE m.state='done' AND m.author='coordinator' AND json_extract(c.record,'$.state')='done' GROUP BY m.request_id
),
-- An open structured decision gates ClaimACP until its answer wakes the
-- coordinator. Archival and blocked assignments are also claim-time gates.
-- Neither loses a proven wake. A plain outgoing message, however, can leave
-- the coordinator waiting indefinitely for a particular participant.
candidates AS (
 SELECT c.request_id,c.id,v.seq AS submitted,v.author,d.seq AS completed,
        (SELECT max(h.seq) FROM handoffs h WHERE h.request_id=c.request_id AND h.seq>v.seq
         AND (d.seq IS NULL OR h.seq>d.seq OR h.recipient=c.id)) AS handoff
 FROM request_cards c JOIN exhausted e ON e.request_id=c.request_id
 LEFT JOIN completion d ON d.request_id=c.request_id
 LEFT JOIN moves v ON v.request_id=c.request_id AND v.card_id=c.id AND v.version=json_extract(c.record,'$.version') AND v.state='review'
 WHERE json_extract(c.record,'$.state')='review'
),
dispositions AS (
 SELECT c.request_id,CASE
  WHEN c.submitted IS NULL OR c.author!=c.id OR EXISTS (SELECT 1 FROM handoffs u WHERE u.request_id=c.request_id AND u.seq IS NULL) THEN 1
  -- A later message might answer the handoff, but v8 recorded no reply-to ID.
  WHEN EXISTS (SELECT 1 FROM messages m WHERE m.request_id=c.request_id AND m.author=h.recipient AND m.recipient='coordinator' AND m.seq>h.seq) THEN 1
  -- A message to a different developer has no link to this candidate.
  -- A developer who already consumed a handoff may have stopped after
  -- answering someone else. A newer inquiry can also set directed again.
  WHEN h.recipient!='owner' AND (h.recipient!=c.id OR coalesce(a.directed,0)=0
       OR EXISTS (SELECT 1 FROM messages m WHERE m.request_id=c.request_id AND m.recipient=h.recipient AND m.seq>h.seq)) THEN 1
  WHEN h.seq IS NOT NULL THEN 0
  WHEN c.completed IS NULL OR c.completed<c.submitted THEN 1
  -- An earlier question to the owner cannot be linked to either card.
  WHEN EXISTS (SELECT 1 FROM handoffs u WHERE u.request_id=c.request_id AND u.recipient='owner' AND u.seq>c.submitted) THEN 1
  ELSE 2 END AS disposition
 FROM candidates c LEFT JOIN handoffs h ON h.request_id=c.request_id AND h.seq=c.handoff
 LEFT JOIN acp_assignments a ON a.request_id=c.request_id AND a.participant=h.recipient
)
-- One proven review needs one coordinator turn. For an ambiguous history
-- alone, record one owner diagnostic; a known outbound handoff keeps waiting.
SELECT request_id,max(disposition)=2 FROM dispositions GROUP BY request_id HAVING max(disposition)>0
