package store

import "testing"

func TestOpenTransactionSamplerQuery(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect != "mysql" {
		t.Skip()
	}
	read, err := f.db.BeginTx(t.Context(), metadataReadOptions(f.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	var n int
	if err := read.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_states`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	var v [9]int
	if err := f.db.DB.QueryRowContext(t.Context(), `SELECT p.*,t.* FROM  (SELECT COALESCE(SUM(ro AND NOT single AND running),0),COALESCE(SUM(ro AND NOT single AND NOT running),0),COALESCE(SUM(NOT ro AND NOT single AND running),0),COALESCE(SUM(NOT ro AND NOT single AND NOT running),0),COALESCE(SUM(single),0) FROM   (SELECT x.ACCESS_MODE='READ ONLY' AS ro,x.AUTOCOMMIT='YES' AS single,EXISTS(SELECT 1 FROM performance_schema.events_statements_current s WHERE s.THREAD_ID=x.THREAD_ID AND s.END_EVENT_ID IS NULL) AS running    FROM performance_schema.events_transactions_current x WHERE x.STATE='ACTIVE' AND x.THREAD_ID<>PS_CURRENT_THREAD_ID()) y) p,  (SELECT COUNT(*),COALESCE(SUM(trx_is_read_only),0),COALESCE(SUM(trx_is_read_only=1 AND trx_autocommit_non_locking=1),0),COALESCE(SUM(trx_state='LOCK WAIT'),0) FROM information_schema.INNODB_TRX) t`).Scan(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &v[7], &v[8]); err != nil {
		t.Fatal(err)
	}
	t.Logf("sampler %v", v)
	if v[1] < 1 || v[6] < 1 {
		t.Fatalf("the idle read-only transaction is missing: %v", v)
	}
}
