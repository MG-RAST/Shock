package versions

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"os"
	"strconv"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Version struct {
	Name    string `bson:"name" json:"name"`
	Version int    `bson:"version" json:"version"`
}

type Versions []Version

var VersionMap = make(map[string]int)

func Initialize() (err error) {
	c := db.Collection("Versions")
	c.Indexes().CreateOne(vctx, mongo.IndexModel{Keys: bson.D{{Key: "name", Value: 1}}, Options: options.Index().SetUnique(true)})
	var versions = new(Versions)
	err = findAll(c, versions)
	for _, v := range *versions {
		VersionMap[v.Name] = v.Version
	}
	return
}

func Print() (err error) {
	fmt.Printf("##### Versions ####\n")
	c := db.Collection("Versions")
	var versions = new(Versions)
	if err = findAll(c, versions); err != nil {
		return err
	}
	for _, v := range *versions {
		fmt.Printf("name: %v\tversion number: %v\n", v.Name, v.Version)
	}
	fmt.Println("")
	return
}

func PushVersionsToDatabase() (err error) {
	c := db.Collection("Versions")
	for k, v := range conf.VERSIONS {
		if _, err = c.UpdateOne(vctx, db.M{"name": k}, db.M{"$set": db.M{"name": k, "version": v}}, options.UpdateOne().SetUpsert(true)); err != nil {
			return err
		}
	}
	return
}

func RunVersionUpdates() (err error) {
	// get ACL versions
	confVersionACL, ok1 := conf.VERSIONS["ACL"]
	dbVersionACL, ok2 := VersionMap["ACL"]

	// skip version updates if database is empty / new shock deploy
	c := db.Collection("Nodes")
	num, err := c.CountDocuments(vctx, db.M{})
	if err != nil {
		return err
	}
	if num == 0 {
		return nil
	}

	// Upgrading databases with ACL schema before version 2
	if (ok1 && confVersionACL >= 2) && (!ok2 || (ok2 && dbVersionACL < 2)) {
		consoleReader := bufio.NewReader(os.Stdin)
		fmt.Print("The ACL schema version in your database needs updating to version 2.  Would you like the update to run? (y/n): ")
		//text, _ := consoleReader.ReadString('\n')
		text := ""
		if conf.FORCE_YES {
			text = "y"
		} else {
			text, _ = consoleReader.ReadString('\n')
		}
		if text[0] == 'y' {
			// Checking database to see if "public" already exists in a Node's ACL's somewhere.
			c := db.Collection("Nodes")
			nCount, err := countOf(c, db.M{})
			if err != nil {
				return err
			}
			oCount, err := countOf(c, db.M{"acl.owner": "public"})
			if err != nil {
				return err
			}
			rCount, err := countOf(c, db.M{"acl.read": "public"})
			if err != nil {
				return err
			}
			wCount, err := countOf(c, db.M{"acl.write": "public"})
			if err != nil {
				return err
			}
			dCount, err := countOf(c, db.M{"acl.delete": "public"})
			if err != nil {
				return err
			}
			if oCount > 0 || rCount > 0 || wCount > 0 || dCount > 0 {
				fmt.Println("There are \"public\" strings already present in some of your Node ACL's:")
				fmt.Println("Total number of nodes: " + strconv.Itoa(nCount))
				fmt.Println("Number of nodes with \"public\" in owner ACL: " + strconv.Itoa(oCount))
				fmt.Println("Number of nodes with \"public\" in read ACL: " + strconv.Itoa(rCount))
				fmt.Println("Number of nodes with \"public\" in write ACL: " + strconv.Itoa(wCount))
				fmt.Println("Number of nodes with \"public\" in delete ACL: " + strconv.Itoa(dCount))
				fmt.Print("Your database may be in a mixed state, would you like to run the update anyway? (y/n): ")
				if conf.FORCE_YES {
					text = "y"
				} else {
					text, _ = consoleReader.ReadString('\n')
				}
			}

			if text[0] == 'y' {
				fmt.Println("Updating ACL's to version 2")
				if _, err = c.UpdateMany(vctx, db.M{"acl.owner": ""}, db.M{"$set": db.M{"acl.owner": "public"}}); err != nil {
					return err
				}
				if _, err = c.UpdateMany(vctx, db.M{"acl.read": db.M{"$size": 0}}, db.M{"$push": db.M{"acl.read": "public"}}); err != nil {
					return err
				}
				if _, err = c.UpdateMany(vctx, db.M{"acl.write": db.M{"$size": 0}}, db.M{"$push": db.M{"acl.write": "public"}}); err != nil {
					return err
				}
				if _, err = c.UpdateMany(vctx, db.M{"acl.delete": db.M{"$size": 0}}, db.M{"$push": db.M{"acl.delete": "public"}}); err != nil {
					return err
				}
				c := db.Collection("Versions")
				if _, err = c.UpdateOne(vctx, db.M{"name": "ACL"}, db.M{"$set": db.M{"name": "ACL", "version": 2}}, options.UpdateOne().SetUpsert(true)); err != nil {
					return err
				}
				fmt.Println("ACL schema version 2 update complete.")
			} else {
				os.Exit(0)
			}
		} else {
			fmt.Println("Exiting.")
			os.Exit(0)
		}
	}

	// get Node versions
	confVersionNode, ok1 := conf.VERSIONS["Node"]
	dbVersionNode, ok2 := VersionMap["Node"]

	// Updating databases with Node schema before version 2
	// removing 'public' field
	if (ok1 && confVersionNode >= 2) && (!ok2 || (ok2 && dbVersionNode < 2)) {
		consoleReader := bufio.NewReader(os.Stdin)
		fmt.Print("The Node schema version in your database needs updating to version 2.  Would you like the update to run? (y/n): ")
		text := ""
		if conf.FORCE_YES {
			text = "y"
		} else {
			text, _ = consoleReader.ReadString('\n')
		}
		if text[0] == 'y' {
			c := db.Collection("Nodes")
			fmt.Println("Updating Nodes to version 2")
			if _, err = c.UpdateMany(vctx, db.M{}, db.M{"$unset": db.M{"public": 1}}); err != nil {
				return err
			}
			fmt.Println("Node schema version 2 update complete.")
		} else {
			fmt.Println("Exiting.")
			os.Exit(0)
		}
	}

	// Updating databases with Node schema before version 3
	// move parts info from file in node dir to part of node document
	if (ok1 && confVersionNode >= 3) && (!ok2 || (ok2 && dbVersionNode < 3)) {
		consoleReader := bufio.NewReader(os.Stdin)
		fmt.Print("The Node schema version in your database needs updating to version 3.  Would you like the update to run? (y/n): ")
		text := ""
		if conf.FORCE_YES {
			text = "y"
		} else {
			text, _ = consoleReader.ReadString('\n')
		}
		if text[0] == 'y' {
			// query for parts nodes with no md5sum
			var n = new(node.Node)
			updated := 0
			query := db.M{"$and": []db.M{db.M{"type": "parts"}, db.M{"file.checksum.md5": db.M{"$exists": false}}}}
			// get node iter
			c := db.Collection("Nodes")
			cur, err := c.Find(vctx, query)
			if err != nil {
				return err
			}
			defer cur.Close(vctx)
			for cur.Next(vctx) {
				n = new(node.Node)
				if err = cur.Decode(n); err != nil {
					return err
				}
				//fmt.Println("Processing node: " + n.Id)
				pfile, perr := ioutil.ReadFile(n.Path() + "/parts/parts.json")
				// have file and no parts in node document - fix it
				if (perr == nil) && (n.Parts == nil) {
					pl := &node.PartsList{}
					if err = json.Unmarshal(pfile, &pl); err != nil {
						return err
					}
					n.Parts = pl
					if err = n.Save(); err != nil {
						return fmt.Errorf("node %s: %w", n.Id, err)
					}
					// remove the parts file only once the node holds the list
					if err = os.RemoveAll(n.Path() + "/parts/parts.json"); err != nil {
						return err
					}
					updated += 1
				}
			}
			if err = cur.Err(); err != nil {
				return err
			}
			fmt.Println(fmt.Sprintf("Node schema version 3 update complete, updated %d nodes.", updated))
		} else {
			fmt.Println("Exiting.")
			os.Exit(0)
		}
	}

	// Updating databases with Node schema before version 4
	// add timestamp for file info and each index info
	if (ok1 && confVersionNode >= 4) && (!ok2 || (ok2 && dbVersionNode < 4)) {
		consoleReader := bufio.NewReader(os.Stdin)
		fmt.Print("The Node schema version in your database needs updating to version 4.  Would you like the update to run? (y/n): ")
		utext := ""
		if conf.FORCE_YES {
			utext = "y"
		} else {
			utext, _ = consoleReader.ReadString('\n')
		}
		if utext[0] == 'y' {
			fmt.Print("Would you like to update node info with timestamps from disk (otherwise current time is used)? (y/n): ")
			ftext := ""
			if conf.FORCE_YES {
				ftext = "y"
			} else {
				ftext, _ = consoleReader.ReadString('\n')
			}
			// query for all nodes with a file md5sum
			var n = new(node.Node)
			updated := 0
			query := db.M{"$and": []db.M{db.M{"file.checksum.md5": db.M{"$exists": true}}, db.M{"file.checksum.md5": db.M{"$ne": ""}}}}
			// get node iter
			c := db.Collection("Nodes")
			cur, err := c.Find(vctx, query)
			if err != nil {
				return err
			}
			defer cur.Close(vctx)
			for cur.Next(vctx) {
				n = new(node.Node)
				if err = cur.Decode(n); err != nil {
					return err
				}
				//fmt.Println("Processing node: " + n.Id)
				if ftext[0] == 'y' {
					// update file info from disk
					if fileStat, ferr := os.Stat(n.FilePath()); ferr == nil {
						n.File.CreatedOn = fileStat.ModTime()
					} else {
						n.File.CreatedOn = time.Now()
					}
				} else {
					// update file info with current
					n.File.CreatedOn = time.Now()
				}
				// update index time
				for idxtype, idxinfo := range n.Indexes {
					if ftext[0] == 'y' {
						idxpath := n.IndexPath() + "/" + idxtype + ".idx"
						if idxStat, ierr := os.Stat(idxpath); ierr == nil {
							idxinfo.CreatedOn = idxStat.ModTime()
						} else {
							idxinfo.CreatedOn = time.Now()
						}
					} else {
						idxinfo.CreatedOn = time.Now()
					}
					n.Indexes[idxtype] = idxinfo
				}
				if err = n.Save(); err != nil {
					return fmt.Errorf("node %s: %w", n.Id, err)
				}
				updated += 1
			}
			if err = cur.Err(); err != nil {
				return err
			}
			fmt.Println(fmt.Sprintf("Node schema version 4 update complete, updated %d nodes.", updated))
		} else {
			fmt.Println("Exiting.")
			os.Exit(0)
		}
	}

	return
}

// vctx is used for schema upgrades, which may run for a long time on large databases.
var vctx = context.Background()

func findAll(c *mongo.Collection, versions *Versions) error {
	cur, err := c.Find(vctx, db.M{})
	if err != nil {
		return err
	}
	return cur.All(vctx, versions)
}

func countOf(c *mongo.Collection, q db.M) (int, error) {
	n, err := c.CountDocuments(vctx, q)
	return int(n), err
}
