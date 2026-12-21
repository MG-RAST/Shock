package location

import (
	"fmt"
	"net/http"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/go-chi/chi/v5"
)

// Load location
func Load(locID string) (loc *conf.LocationConfig, err error) {
	loc, ok := conf.LocationsMap[locID]
	if !ok {
		err = fmt.Errorf("(Location->Load) Location %s not found", locID)
		return
	}
	return
}

// LocRequest support GET for info|present|missing|inflight
func LocRequest(w http.ResponseWriter, r *http.Request) {

	locationID := chi.URLParam(r, "loc")
	function := chi.URLParam(r, "function")

	rmeth := r.Method

	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// public user cannot use this
	if (u == nil) && conf.USE_AUTH {
		errMsg := "admin required"
		responder.RespondWithError(w, r, http.StatusUnauthorized, errMsg)
		return
	}

	if (u != nil) && (!u.Admin) && conf.USE_AUTH {
		errMsg := e.UnAuth
		responder.RespondWithError(w, r, http.StatusInternalServerError, errMsg)
		return
	}

	if rmeth != "GET" {
		errMsg := fmt.Sprintf("(LocRequest) %s not supported", rmeth)
		responder.RespondWithError(w, r, http.StatusInternalServerError, errMsg)
		return
	}

	locConf, err := Load(locationID)
	if err != nil {
		responder.RespondWithError(w, r, http.StatusInternalServerError, err.Error())

		return
	}

	// ensure we only list nodes with Priority higher or equal to the one defined for the location

	MinPrio := locConf.MinPriority

	nodes := node.Nodes{}

	switch function {

	case "missing":
		// list all nodes without Location set or marked as Location.stored==false  MongoDB
		nodes.GetAllWithDataHolders(missingQuery(locationID, MinPrio))
		responder.RespondWithData(w, r, nodes)
		return

	// 	list all nodes marked as stored==true in Location in MongoDB
	case "present":
		nodes.GetAllWithDataHolders(presentQuery(locationID))
		responder.RespondWithData(w, r, nodes)
		return

		// // list all nodes marked as Location.stored==false and priority
	case "inflight":
		nodes.GetAllWithDataHolders(inflightQuery(locationID, MinPrio))
		responder.RespondWithData(w, r, nodes)
		return

		// list all nodes that need to be restored from tape
	case "restore":
		nodes.GetAllWithDataHolders(restoreQuery())
		responder.RespondWithData(w, r, nodes)
		return

	//return config info for Node.
	case "info":
		responder.RespondWithData(w, r, locConf)
		return

	default:

		errMsg := fmt.Sprintf("(Location) %s not supported", function)
		responder.RespondWithError(w, r, http.StatusInternalServerError, errMsg)

	}

	return
}

// minPriorityQuery matches nodes whose priority is at least the location's MinPriority.
func minPriorityQuery(minPrio int) db.M {
	return db.M{"priority": db.M{"$gte": minPrio}}
}

// notStoredAtQuery matches nodes that have an entry for locationID that is not
// marked stored. Location.Stored is omitted from the document when false, so
// "not stored" is expressed as $ne true (matches both absent and false).
func notStoredAtQuery(locationID string) db.M {
	return db.M{"locations": db.M{"$elemMatch": db.M{"id": locationID, "stored": db.M{"$ne": true}}}}
}

// missingQuery lists nodes with priority >= minPrio that are not stored at
// locationID: the location entry exists but is not stored, the node has other
// locations only, or the node has no locations at all.
func missingQuery(locationID string, minPrio int) db.M {
	// 1) nodes that have the location entry but are not stored there
	locationStoredFalseQuery := notStoredAtQuery(locationID)
	// 2) nodes whose locations array does not contain the location
	noLocationQuery := db.M{"locations.id": db.M{"$ne": locationID}}
	// 3) nodes without a locations array
	locationArrayMissing := db.M{"locations": db.M{"$exists": false}}

	allNodesLocationMissingQuery := db.M{"$or": []db.M{locationStoredFalseQuery, noLocationQuery, locationArrayMissing}}
	return db.M{"$and": []db.M{allNodesLocationMissingQuery, minPriorityQuery(minPrio)}}
}

// presentQuery lists nodes marked stored at locationID.
func presentQuery(locationID string) db.M {
	return db.M{"locations": db.M{"$elemMatch": db.M{"id": locationID, "stored": true}}}
}

// inflightQuery lists nodes with priority >= minPrio that have an entry for
// locationID that is not yet marked stored.
func inflightQuery(locationID string, minPrio int) db.M {
	return db.M{"$and": []db.M{notStoredAtQuery(locationID), minPriorityQuery(minPrio)}}
}

// restoreQuery lists nodes marked for restore (Node.Restore).
func restoreQuery() db.M {
	return db.M{"restore": true}
}
