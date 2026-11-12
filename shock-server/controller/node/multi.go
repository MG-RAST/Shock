package node

import (
	"fmt"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
	"github.com/MG-RAST/Shock/shock-server/db"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	RangeRegex = regexp.MustCompile(`^([\[\]]{1})(.*);(.*)([\]\[]{1})$`)
)

const (
	longDateForm  = "2006-01-02T15:04:05-07:00"
	shortDateForm = "2006-01-02"
)

// GET: /node
// To do:
// - Iterate node queries
func (cr *NodeController) ReadMany(w http.ResponseWriter, r *http.Request) {
	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// Gather query params
	query := r.URL.Query()

	// Setup query and nodes objects
	// Note: query is composed of 3 sub-query objects:
	// 1) qPerm - user permissions (system-defined)
	// 2) qOpts - query options (user-defined)
	// 3) qAcls - ACL queries (user-defined)
	q := db.M{}
	qPerm := db.M{}
	qOpts := db.M{}
	qAcls := db.M{}
	nodes := node.Nodes{}

	if u != nil {
		// Skip this part if user is an admin
		if !u.Admin {
			qPerm["$or"] = []db.M{db.M{"acl.read": "public"}, db.M{"acl.read": u.Uuid}, db.M{"acl.owner": u.Uuid}}
		}
	} else {
		// User is anonymous
		if conf.ANON_READ {
			// select on only nodes that are publicly readable
			qPerm["acl.read"] = "public"
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// db.M is a convenient alias for a map[string]interface{} map, useful for dealing with BSON in a native way.
	var OptsMArray []db.M

	// Gather params to make db query. Do not include the following list.
	if _, ok := query["query"]; ok {
		paramlist := map[string]int{"query": 1, "limit": 1, "offset": 1, "order": 1, "direction": 1, "distinct": 1, "download_url": 1, "file_name": 1, "archive": 1}
		for key := range query {
			if _, found := paramlist[key]; !found {
				keyStr := fmt.Sprintf("attributes.%s", key)
				for _, value := range query[key] {
					if value != "" {
						OptsMArray = append(OptsMArray, parseOption(keyStr, value))
					} else {
						OptsMArray = append(OptsMArray, db.M{keyStr: map[string]bool{"$exists": true}})
					}
				}
			}
		}
	} else if _, ok := query["querynode"]; ok {
		paramlist := map[string]int{"querynode": 1, "limit": 1, "offset": 1, "order": 1, "direction": 1, "distinct": 1, "download_url": 1, "file_name": 1, "archive": 1, "owner": 1, "read": 1, "write": 1, "delete": 1, "public_owner": 1, "public_read": 1, "public_write": 1, "public_delete": 1}
		for key := range query {
			if _, found := paramlist[key]; !found {
				for _, value := range query[key] {
					if value != "" {
						OptsMArray = append(OptsMArray, parseOption(key, value))
					} else {
						OptsMArray = append(OptsMArray, db.M{key: map[string]bool{"$exists": true}})
					}
				}
			}
		}
	}

	if len(OptsMArray) > 0 {
		qOpts["$and"] = OptsMArray
	}

	// db.M is a convenient alias for a map[string]interface{} map, useful for dealing with BSON in a native way.
	var AclsMArray []db.M

	// Allowing user to query based on ACL's with a comma-separated list of users.
	// Restricting ACL queries to just the querynode operation.
	// Users can be written as a username or a UUID.
	if _, qok := query["querynode"]; qok {
		for _, atype := range []string{"owner", "read", "write", "delete"} {
			if _, ok := query[atype]; ok {
				users := strings.Split(query.Get(atype), ",")
				for _, v := range users {
					if util.IsUUID(v) {
						AclsMArray = append(AclsMArray, db.M{"acl." + atype: v})
					} else {
						u := user.User{Username: v}
						if err = u.SetMongoInfo(); err != nil {
							err_msg := "err@node_ReadMany: (SetMongoInfo) " + err.Error()
							logger.Error(err_msg)
							responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
							return
						}
						AclsMArray = append(AclsMArray, db.M{"acl." + atype: u.Uuid})
					}
				}
			}
		}
		// Allowing users to query based on whether ACL is public
		for _, atype := range []string{"owner", "read", "write", "delete"} {
			if _, ok := query["public_"+atype]; ok {
				AclsMArray = append(AclsMArray, db.M{"acl." + atype: "public"})
			}
		}
	}

	if len(AclsMArray) > 0 {
		qAcls["$and"] = AclsMArray
	}

	// Combine permissions query with query parameters and ACL query into one AND clause
	q["$and"] = []db.M{qPerm, qOpts, qAcls}

	// process distinct query
	if _, ok := query["distinct"]; ok {
		dField := query.Get("distinct")
		if !node.HasAttributeField(dField) {
			err_msg := "unable to run distinct query on non-indexed attributes field: " + dField
			logger.Error("err@node_ReadMany: (HasAttributeField) " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		results, err := node.DbFindDistinct(q, dField)
		if err != nil {
			err_msg := "err@node_ReadMany: (DbFindDistinct) " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		responder.RespondWithData(w, r, results)
		return
	}

	// defaults
	order := "created_on"
	direction := "-"
	limit := 25
	offset := 0

	// get from query
	if _, ok := query["query"]; ok {
		if _, ok := query["order"]; ok {
			order = fmt.Sprintf("attributes.%s", query.Get("order"))
		}
	} else {
		if _, ok := query["order"]; ok {
			order = query.Get("order")
		}
	}
	if _, ok := query["direction"]; ok {
		if query.Get("direction") == "asc" {
			direction = ""
		}
	}
	if _, ok := query["limit"]; ok {
		limit = util.ToInt(query.Get("limit"))
	}
	if _, ok := query["offset"]; ok {
		offset = util.ToInt(query.Get("offset"))
	}

	// Get nodes from db
	order = direction + order
	count, err := nodes.GetPaginated(q, limit, offset, order)
	if err != nil {
		err_msg := "err@node_ReadMany: (GetPaginated) " + err.Error()
		logger.Error(err_msg)
		responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
		return
	}

	// process preauth url request, requires archive option
	if _, ok := query["download_url"]; ok {
		// add options - set defaults first
		options := map[string]string{}
		options["archive"] = "zip" // default is zip
		if _, ok := query["archive"]; ok {
			if archive.IsValidToArchive(query.Get("archive")) {
				options["archive"] = query.Get("archive")
			}
		}
		preauthId := util.RandString(20)
		if _, ok := query["file_name"]; ok {
			options["filename"] = query.Get("file_name")
		} else {
			options["filename"] = preauthId
		}
		if !strings.HasSuffix(options["filename"], options["archive"]) {
			options["filename"] = options["filename"] + "." + options["archive"]
		}
		// get valid nodes
		var nodeIds []string
		var totalBytes int64
		for _, n := range nodes {
			if n.HasFile() && !n.HasFileLock() {
				nodeIds = append(nodeIds, n.Id)
				totalBytes += n.File.Size
			}
		}
		if len(nodeIds) == 0 {
			err_msg := "err@node_ReadMany: (download_url) no available files found"
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		// set preauth
		if p, err := preauth.New(preauthId, "download", nodeIds, options); err != nil {
			err_msg := "err@node_ReadMany: (download_url) " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
		} else {
			data := preauth.PreAuthResponse{
				Url:       util.ApiUrl(r) + "/preauth/" + p.Id,
				ValidTill: p.ValidTill.Format(time.ANSIC),
				Format:    options["archive"],
				Filename:  options["filename"],
				Files:     len(nodeIds),
				Size:      totalBytes,
			}
			responder.RespondWithData(w, r, data)
		}
		return
	}

	responder.RespondWithPaginatedData(w, r, nodes, limit, offset, count)
}

func parseOption(key string, value string) db.M {
	not := false
	// If value starts with ! then set flag to encapsulate query with $not operator and
	//  remove ! character from the beginning of the value string
	if value[0] == '!' {
		value = value[1:]
		not = true
	}

	// Parsing query option into db.M query object
	opt := db.M{}

	// Only one of the following conditions can be met at a time
	// mongodb doesn't allow for negating the entire query so the logic
	//   has to be written for each case below when the not flag is set.
	if numValue, err := strconv.Atoi(value); err == nil {
		// numeric values
		if not {
			opt = db.M{"$and": []db.M{db.M{key: db.M{"$ne": value}}, db.M{key: db.M{"$ne": numValue}}}}
		} else {
			opt = db.M{"$or": []db.M{db.M{key: value}, db.M{key: numValue}}}
		}
	} else if value == "null" {
		// value is "null" => nil
		if not {
			opt = db.M{"$and": []db.M{db.M{key: db.M{"$ne": value}}, db.M{key: db.M{"$ne": nil}}}}
		} else {
			opt = db.M{"$or": []db.M{db.M{key: value}, db.M{key: nil}}}
		}
	} else if matches := RangeRegex.FindStringSubmatch(value); len(matches) > 0 {
		// value matches the regex for a range
		lowerBound := db.M{}
		upperBound := db.M{}
		var val1 interface{} = matches[2]
		var val2 interface{} = matches[3]
		parseTypedValue(&val1)
		parseTypedValue(&val2)
		if not {
			if matches[1] == "[" {
				lowerBound = db.M{key: db.M{"$lt": val1}}
			} else {
				lowerBound = db.M{key: db.M{"$lte": val1}}
			}
			if matches[4] == "]" {
				upperBound = db.M{key: db.M{"$gt": val2}}
			} else {
				upperBound = db.M{key: db.M{"$gte": val2}}
			}
			opt = db.M{"$or": []db.M{lowerBound, upperBound}}
		} else {
			if matches[1] == "[" {
				lowerBound = db.M{key: db.M{"$gte": val1}}
			} else {
				lowerBound = db.M{key: db.M{"$gt": val1}}
			}
			if matches[4] == "]" {
				upperBound = db.M{key: db.M{"$lte": val2}}
			} else {
				upperBound = db.M{key: db.M{"$lt": val2}}
			}
			opt = db.M{"$and": []db.M{lowerBound, upperBound}}
		}
	} else if string(value[0]) == "*" || string(value[len(value)-1]) == "*" {
		// value starts or ends with wildcard, or both
		// Note: The $not operator could probably be used for some of these queries but
		//       the $not operator does not support operations with the $regex operator
		//       thus I have built the opposite regexes below for the "not" option.
		if not {
			if string(value[0]) != "*" {
				value = value[0 : len(value)-1]
				opt = db.M{key: db.M{"$regex": "^(?!" + value + ").*$"}}
			} else if string(value[len(value)-1]) != "*" {
				value = value[1:]
				opt = db.M{key: db.M{"$regex": "^.*(?<!" + value + ")$"}}
			} else {
				value = value[1 : len(value)-1]
				opt = db.M{key: db.M{"$regex": "^((?!" + value + ").)*$"}}
			}
		} else {
			if string(value[0]) != "*" {
				value = value[0 : len(value)-1]
				opt = db.M{key: db.M{"$regex": "^" + value}}
			} else if string(value[len(value)-1]) != "*" {
				value = value[1:]
				opt = db.M{key: db.M{"$regex": value + "$"}}
			} else {
				value = value[1 : len(value)-1]
				opt = db.M{key: db.M{"$regex": value}}
			}
		}
	} else {
		if not {
			opt = db.M{key: db.M{"$ne": value}}
		} else {
			opt = db.M{key: value}
		}
	}
	return opt
}

func parseTypedValue(i *interface{}) {
	if val, err := strconv.Atoi((*i).(string)); err == nil {
		*i = val
	} else if t, err := time.Parse(longDateForm, (*i).(string)); err == nil {
		*i = t
	} else if t, err := time.Parse(shortDateForm, (*i).(string)); err == nil {
		*i = t
	}
	return
}
