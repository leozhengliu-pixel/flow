package main

import (
	"context"
	"database/sql"
	"fmt"
	_ "github.com/go-sql-driver/mysql"
	"net/url"
	"os"
	"regexp"
	"time"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}
func main() {
	u, err := url.Parse(os.Getenv("FLOW_DATABASE_URL"))
	must(err)
	pw, _ := u.User.Password()
	if u.Scheme != "mysql" || u.Host != "127.0.0.1:25834" || u.Path != "/flow_run" || u.User.Username() != "flow" || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(pw) {
		panic("expected diagnostic db")
	}
	db, err := sql.Open("mysql", "flow:"+pw+"@tcp("+u.Host+")/flow_run?timeout=3s")
	must(err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	switch os.Args[1] {
	case "prepare":
		var n int
		must(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.processlist WHERE db=DATABASE() AND id<>CONNECTION_ID()").Scan(&n))
		if n != 0 || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(os.Args[2]) {
			panic("clone not ready")
		}
		_, err = db.ExecContext(ctx, "CREATE TABLE loadrig_project_clone (id INTEGER PRIMARY KEY, marker VARCHAR(32) NOT NULL)")
		must(err)
		_, err = db.ExecContext(ctx, "INSERT INTO loadrig_project_clone VALUES (1,?)", os.Args[2])
		must(err)
	case "prepared":
		_, err = db.ExecContext(ctx, "DROP TABLE loadrig_project_clone")
		must(err)
	case "counts":
		var events, jobs int64
		must(db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM domain_events WHERE event_type='project.updated'),(SELECT COUNT(*) FROM post_commit_jobs)").Scan(&events, &jobs))
		fmt.Println(events, jobs)
	case "revision":
		var phase int
		var rev int64
		must(db.QueryRowContext(ctx, `SELECT p.phase,(SELECT COALESCE(SUM(r.revision),0) FROM workspace_cache_revisions r
   WHERE r.workspace_key=w.workspace_key AND r.kind='projects_catalog')
   FROM workspace_states w JOIN project_split_state p ON p.workspace_id=w.workspace_id
   JOIN metadata_catalog_collections c ON c.workspace_key=w.workspace_key
   WHERE w.workspace_key='test-workspace' AND p.checkpoint='' AND c.field='projects'
   AND c.phase=2 AND c.omissions=0 AND c.revision<>''`).Scan(&phase, &rev))
		if phase != 5 || rev < 0 {
			panic("catalog not ready")
		}
		fmt.Println(rev)
	default:
		panic("unexpected command")
	}
}
