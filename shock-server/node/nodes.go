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

func (n *Nodes) GetPaginated(q db.M, limit int, offset int, order string) (count int, err error) {
	count, err = dbFind(withoutDataHolders(q), n, order, map[string]int{"limit": limit, "offset": offset})
	return
}
