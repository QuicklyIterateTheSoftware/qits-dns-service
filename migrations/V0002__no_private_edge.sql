-- The private edge is retired (qits-3261): no PrivateEdgeAnnounced is read and no name answers a
-- tunnel address, so its newest announcement per application goes.
drop table dns_tunnel;
