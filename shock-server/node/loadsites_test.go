package node

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Load hides data holders, loadAny does not: every caller has to be on the
// right side. This lists the callers of both in the server (non-test files
// of node/, controller/ and location/) as "file function callee" and
// compares them with the list below. A new caller fails here until it is
// added to the list: decide first whether it serves an API request on the
// node itself (Load) or serves, stores or removes the data file of an id
// that may belong to a deleted node kept as data holder (loadAny).
func TestLoadCallersAreClassified(t *testing.T) {
	want := []string{
		// internal: must see a data holder
		"node/copysource.go lockCopySource loadAny", // the node owning the data file of the source
		"node/dataholder.go tryCollectDataHolder loadAny",
		"node/db.go loadForDataAdmin loadAny", // locations and restore requests: a holder for an admin only
		"node/expire.go cacheEvictionGuard loadAny",
		"node/node.go delete loadAny", // under the lock: gone or holder ends the delete
		"node/nodearchive.go processNodeArchive loadAny",
		"node/nodearchive.go processNodeArchive loadAny",
		"node/nodearchive.go recordNodeArchive loadAny",
		"node/remotedelete.go processRemoteDelete loadAny",
		"node/remotedelete.go queueRemoteDeletes loadAny",
		"node/undelete.go Undelete loadAny", // a data holder has the id: nothing to undelete
		"node/undelete.go Undelete loadAny", // again: the node it stored
		"node/undelete.go undeleteDataCheck loadAny", // a virtual part, also as data holder
		"node/undelete.go undeleteDataCheck loadAny", // the owner of the data file, also as data holder
		"node/uploader.go processUpload loadAny",
		"node/util.go FMOpen loadAny",
		"node/util.go FMOpen loadAny", // again, once the data file is reserved
		// API: a data holder is not found
		"controller/node/acl/acl.go AclRequest Load",
		"controller/node/acl/acl.go AclTypedRequest Load",
		"controller/node/acl/acl.go AclTypedRequest Load",
		"controller/node/create.go Create Load",
		"controller/node/delete.go Delete Load",
		"controller/node/index/index.go IndexTypedRequest Load",
		"controller/node/single.go Read Load",
		"controller/node/update.go Replace Load",
		"controller/node/update.go Replace Load",
		"controller/node/update.go Replace Load",
		"controller/preauth/preauth.go streamDownload Load",
		"node/copysource.go loadSource Load",
		"node/fs.go SetFileFromParts Load",
		"node/fs.go SetFileFromSubset Load",
		"node/index.go AsyncIndexer Load",
		"node/index.go AsyncIndexer Load",
		"node/node.go LockAndLoad Load",
		"node/node.go CreateNodesFromArchiveFor Load",
		"node/node.go handOverDataFile Load", // a copy node
		"node/nodearchive_restore.go restoreSourceFiles Load",
	}
	var got []string
	for _, root := range []string{".", "../controller", "../location"} {
		err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, perr := parser.ParseFile(token.NewFileSet(), p, nil, 0)
			if perr != nil {
				return perr
			}
			abs, _ := filepath.Abs(p)
			rel := abs[strings.LastIndex(abs, "/shock-server/")+len("/shock-server/"):]
			inNode := strings.HasPrefix(rel, "node/") && strings.Count(rel, "/") == 1
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					name := ""
					switch fun := call.Fun.(type) {
					case *ast.Ident:
						if inNode && (fun.Name == "Load" || fun.Name == "loadAny") {
							name = fun.Name
						}
					case *ast.SelectorExpr:
						if x, ok := fun.X.(*ast.Ident); ok && x.Name == "node" && fun.Sel.Name == "Load" {
							name = "Load"
						}
					}
					if name != "" {
						got = append(got, fmt.Sprintf("%s %s %s", rel, fn.Name.Name, name))
					}
					return true
				})
			}
			return nil
		})
		mustOK(t, err)
	}
	sort.Strings(got)
	sort.Strings(want)
	assert.Equal(t, want, got, "callers of Load and loadAny: classify a new one in this test")
}
