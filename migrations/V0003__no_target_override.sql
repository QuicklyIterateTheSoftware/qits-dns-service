-- The target override is gone (qits-3261): every private name answers its service and a public one
-- the node, so nothing reads or writes an override any more.
drop table dns_target;
