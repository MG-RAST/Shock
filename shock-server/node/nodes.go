package node

import (
	"github.com/MG-RAST/Shock/shock-server/db"
)

// Node array type
type Nodes []*Node

func (n *Nodes) DBInit() {
	for i := 0; i < len(*n); i++ {
		(*n)[i].DBInit()
	}
}

func (n *Nodes) GetAll(q db.M) (err error) {
	_, err = dbFind(withoutDataHolders(q), n, "", nil)
	return
}

// GetAllWithDataHolders is GetAll including the data holders (deleted nodes
// kept because other nodes use their data file): for the location API, whose
// callers store, move and restore data files.
func (n *Nodes) GetAllWithDataHolders(q db.M) (err error) {
	_, err = dbFind(q, n, "", nil)
	return
}

func (n *Nodes) GetPaginated(q db.M, limit int, offset int, order string) (count int, err error) {
	count, err = dbFind(withoutDataHolders(q), n, order, map[string]int{"limit": limit, "offset": offset})
	return
}
