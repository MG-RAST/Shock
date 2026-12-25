package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"reflect"
	"strconv"
	"time"

	sc "github.com/MG-RAST/Shock/clients/shock-go"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/archive"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/file/index"
	"github.com/MG-RAST/Shock/shock-server/node/filter"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/util"
	"github.com/go-chi/chi/v5"
)

type responseWrapper struct {
	Data   interface{} `json:"data"`
	Error  *[]string   `json:"error"`
	Status int         `json:"status"`
}

// GET: /node/{id}
func (cr *NodeController) Read(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	u, err := request.Authenticate(r)
	if err != nil && err.Error() != e.NoAuth {
		request.AuthError(err, w, r)
		return
	}

	// public user (no auth) can be used in some cases
	if u == nil {
		if conf.ANON_READ {
			u = &user.User{Uuid: "public"}
		} else {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
			return
		}
	}

	// Load node by id
	n, err := node.Load(id)
	if err != nil {
		if db.IsNotFound(err) {
			logger.Error("err@node_Read: (node.Load) id=" + id + ": " + e.NodeNotFound)
			responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
			return
		} else {
			// In theory the db connection could be lost between
			// checking user and load but seems unlikely.
			err_msg := "err@node_Read: (node.Load) id=" + id + ": " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			return
		}
	}

	rights := n.Acl.CheckUser(u)
	prights := n.Acl.Check("public")
	if rights["read"] == false && u.Admin == false && !n.Acl.OwnedBy(u) && prights["read"] == false {
		logger.Error("err@node_Read: (Authenticate) id=" + id + ": " + e.UnAuth)
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
		return
	}

	// Gather query params
	query := r.URL.Query()

	// ?export: the node directory as a zip for a peer server, for any reader
	if query.Has("export") {
		exportNode(w, r, u, n)
		return
	}

	// a virtual node's data is read from its sources: serving it needs read rights on every source
	if n.File.Virtual && (query.Has("download") || query.Has("download_raw") || query.Has("download_url") || query.Has("download_post") || query.Has("download_idx")) {
		if err = node.CheckSourcesReadable(u, n.File.VirtualParts); err != nil {
			err_msg := "err@node_Read: (CheckSourcesReadable) id=" + id + ": " + err.Error()
			logger.Error(err_msg)
			if errors.Is(err, node.ErrSourceUnauthorized) {
				responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			} else {
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			}
			return
		}
	}
	// set defaults
	filename := n.Id
	if n.File.Name != "" {
		filename = n.File.Name
	}
	var fFunc filter.FilterFunc = nil
	var compressionFormat string = ""
	// use query params if exist
	if _, ok := query["file_name"]; ok {
		filename = query.Get("file_name")
	}
	if _, ok := query["filter"]; ok {
		if filter.Has(query.Get("filter")) {
			fFunc = filter.Filter(query.Get("filter"))
		}
	}
	if _, ok := query["compression"]; ok {
		if archive.IsValidCompress(query.Get("compression")) {
			compressionFormat = query.Get("compression")
		}
	}

	// read restore request
	if _, ok := query["restore"]; ok {

		var data bool
		data = n.GetRestore()
		// this shoudl return true/false
		responder.RespondWithData(w, r, data)
		return
	}

	if _, ok := query["download_idx"]; ok {

		// create a zip file from the idx_directory

		indexfiles := n.IndexFiles()

		var files []*file.FileInfo

		// process nodes
		for _, indexfile := range indexfiles { // loop thru index files

			// get filereader
			nf, err := os.Open(indexfile)
			if err != nil {
				nf.Close()
				continue
			}
			// add to file array
			var fileInfo file.FileInfo

			fileInfo.R = append(fileInfo.R, nf)

			defer nf.Close()

			// add to file info
			fileInfo.Name = path.Base(indexfile)
			files = append(files, &fileInfo)
		}

		zipfilename := fmt.Sprintf("%s.idx.zip", n.Id)

		//	create a read for Zip file	and hand into streamer object
		m := &request.MultiStreamer{
			Files:       files,
			W:           w,
			ContentType: "application/octet-stream",
			Filename:    zipfilename,
			Archive:     "zip", // supported: tar , zip
		}
		if err := m.MultiStream(); err != nil {
			err_msg := "err:@preAuth: " + err.Error()
			logger.Errorf("(single->download_idx) %s ", err_msg)
		}

		return
	}

	// Switch though param flags
	// ?download=1 or ?download_raw=1
	_, download_raw := query["download_raw"]
	if _, ok := query["download"]; ok || download_raw {
		if n.HasFileLock() {
			logger.Error("err@node_Read: id=" + id + ": " + e.NodeFileLock)
			responder.RespondWithError(w, r, http.StatusLocked, e.NodeFileLock)
			return
		}
		if !n.HasFile() {
			logger.Error("err@node_Read: id=" + id + ": " + e.NodeNoFile)
			responder.RespondWithError(w, r, http.StatusBadRequest, e.NodeNoFile)
			return
		}

		_, seek_ok := query["seek"]
		if _, length_ok := query["length"]; seek_ok || length_ok {
			if n.Type == "subset" {
				err_msg := "subset nodes do not currently support seek/length offset retrieval"
				logger.Error("err@node_Read: (subset) id=" + id + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}

			var seek int64
			var length int64
			if !seek_ok {
				seek = 0
				length_str := query.Get("length")
				length, err = strconv.ParseInt(length_str, 10, 0)
				if err != nil {
					err_msg := "length must be an integer value"
					logger.Error("err@node_Read: (seek/length) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				if length > n.File.Size {
					length = n.File.Size
				}
			} else if !length_ok {
				seek_str := query.Get("seek")
				seek, err = strconv.ParseInt(seek_str, 10, 0)
				if err != nil {
					err_msg := "seek must be an integer value"
					logger.Error("err@node_Read: (seek/length) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				length = n.File.Size - seek
			} else {
				seek_str := query.Get("seek")
				seek, err = strconv.ParseInt(seek_str, 10, 0)
				if err != nil {
					err_msg := "seek must be an integer value"
					logger.Error("err@node_Read: (seek/length) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				length_str := query.Get("length")
				length, err = strconv.ParseInt(length_str, 10, 0)
				if err != nil {
					err_msg := "length must be an integer value"
					logger.Error("err@node_Read: (seek/length) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				if length > n.File.Size-seek {
					length = n.File.Size - seek
				}
			}
			fr, err := n.FileReader()
			if err != nil {
				err_msg := "err@node_Read: (node.FileReader) id=" + id + ": " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
				return
			}
			defer fr.Close()
			s := &request.Streamer{R: []file.SectionReader{}, W: w, ContentType: "application/octet-stream", Filename: filename, Size: length, Filter: fFunc, Compression: compressionFormat}
			s.R = append(s.R, io.NewSectionReader(fr, seek, length))
			if err = s.Stream(download_raw); err != nil {
				err_msg := "err:@node_Read: (Stream) id=" + id + ": " + err.Error()
				logger.Error(err_msg)
			}
		} else if _, ok := query["index"]; ok {
			idxName := query.Get("index")
			// check for lock
			if n.HasIndexLock(idxName) {
				logger.Error("err@node_Read: (index) id=" + id + ": " + e.NodeFileLock)
				responder.RespondWithError(w, r, http.StatusBadRequest, e.NodeFileLock)
				return
			}
			//handling bam file
			if idxName == "bai" {
				if n.Type == "subset" {
					err_msg := "subset nodes do not support bam indices"
					logger.Error("err@node_Read: (index/bai) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				if n.KeptFile() {
					logger.Error("err@node_Read: (index/bai) id=" + id + ": " + node.ErrKeptFileBam.Error())
					responder.RespondWithError(w, r, http.StatusBadRequest, node.ErrKeptFileBam.Error())
					return
				}

				s := &request.Streamer{R: []file.SectionReader{}, W: w, ContentType: "application/octet-stream", Filename: filename, Size: n.File.Size, Filter: fFunc, Compression: compressionFormat}

				var region string
				if _, ok := query["region"]; ok {
					//retrieve alingments overlapped with specified region
					region = query.Get("region")
				}
				if region != "" && !request.ValidSamtoolsRegion(region) {
					err_msg := "invalid region: expected <reference name>[:<start>[-<end>]] or *"
					logger.Error("err@node_Read: (index/bai) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				queries := r.URL.Query()
				argv, err := request.ParseSamtoolsArgs(queries)
				if err != nil {
					err_msg := "Invaid args in query url"
					logger.Error("err@node_Read: (index/bai) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				// samtools reads the path: download an evicted cached copy first
				if err = n.FetchData(); err != nil {
					err_msg := "err@node_Read: (index/bai) id=" + id + ": " + err.Error()
					logger.Error(err_msg)
					responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
					return
				}
				// and a missing bai index from the node archive
				n.EnsureBamIndex()
				err = s.StreamSamtools(n.FilePath(), region, argv...)
				if err != nil {
					err_msg := "err:@node_Read: (index/bai) id=" + id + ": " + err.Error()
					logger.Error(err_msg)
				}
				return
			}

			// open file
			fr, err := n.FileReader()
			if err != nil {
				err_msg := "err@node_Read: (node.FileReader) id=" + id + ": " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
				return
			}
			defer fr.Close()

			// load index obj and info
			idxInfo, ok := n.Indexes[idxName]

			if !ok {
				if idxName == "size" {
					// auto-generate size index if missing; the node is loaded
					// again under its lock so that a change saved meanwhile
					// is kept, and saved only if the entry is still missing
					ln, lerr := node.LockAndLoad(n.Id)
					if db.IsNotFound(lerr) {
						// deleted while the read waited for the lock
						logger.Error("err@node_Read: (LockAndLoad) id=" + id + ": " + e.NodeNotFound)
						responder.RespondWithError(w, r, http.StatusNotFound, e.NodeNotFound)
						return
					}
					if lerr != nil {
						err_msg := "err@node_Read: (LockAndLoad) id=" + n.Id + ": " + lerr.Error()
						logger.Error(err_msg)
						responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
						return
					}
					if _, has := ln.Indexes["size"]; !has {
						totalunits := ln.File.Size / conf.CHUNK_SIZE
						m := ln.File.Size % conf.CHUNK_SIZE
						if m != 0 {
							totalunits += 1
						}
						ln.Indexes["size"] = &node.IdxInfo{
							Type:        "size",
							TotalUnits:  totalunits,
							AvgUnitSize: conf.CHUNK_SIZE,
							Format:      "dynamic",
							CreatedOn:   time.Now(),
						}
						err = ln.Save()
					}
					locker.NodeLockMgr.UnlockNode(n.Id)
					idxInfo = ln.Indexes["size"]
					n.Indexes["size"] = idxInfo
					if err != nil {
						err_msg := "Size index could not be auto-generated for node that did not have one."
						logger.Error("err@node_Read: (index/size) id=" + id + ": " + err_msg)
						responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
						return
					}
				} else {
					logger.Error("err@node_Read: (index) id=" + id + ": " + e.InvalidIndex)
					responder.RespondWithError(w, r, http.StatusBadRequest, e.InvalidIndex)
					return
				}
			}

			idx, err := n.DynamicIndex(idxName)
			if err != nil {
				err_msg := "err@node_Read: (DynamicIndex) id=" + id + ": " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}

			if idx.Type() == "virtual" {
				if n.Type == "subset" {
					err_msg := "subset nodes do not currently support virtual indices"
					logger.Error("err@node_Read: (index/virtual) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}

				csize := conf.CHUNK_SIZE
				if _, ok := query["chunk_size"]; ok {
					csize, err = strconv.ParseInt(query.Get("chunk_size"), 10, 64)
					if err != nil {
						err_msg := "Invalid chunk_size"
						logger.Error("err@node_Read: (index/virtual) id=" + id + ": " + err_msg)
						responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
						return
					}
				}
				idx.Set(map[string]interface{}{"ChunkSize": csize})
			}

			var size int64 = 0
			s := &request.Streamer{R: []file.SectionReader{}, W: w, ContentType: "application/octet-stream", Filename: filename, Filter: fFunc, Compression: compressionFormat}

			_, hasPart := query["part"]
			if n.Type == "subset" && idxName == "chunkrecord" {
				recordIdxName := "record"
				recordIdxInfo, ok := n.Indexes[recordIdxName]
				if !ok {
					err_msg := "Invalid request, record index must exist to retrieve chunkrecord index on a subset node."
					logger.Error("err@node_Read: (index/chunkrecord) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
				recordIdx, err := n.DynamicIndex(recordIdxName)
				if err != nil {
					err_msg := "err@node_Read: (DynamicIndex) id=" + id + ": " + err.Error()
					logger.Error(err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}

				// the index files, restored from the node archive if missing
				recordIdxFile := n.IndexFile(recordIdxName)
				if !hasPart {
					// download full subset file
					fullRange := "1-" + strconv.FormatInt(recordIdxInfo.TotalUnits, 10)
					recSlice, err := recordIdx.Range(fullRange, recordIdxFile, recordIdxInfo.TotalUnits)
					if err != nil {
						err_msg := "err@node_Read: (recordIdx.Range) id=" + id + ": " + err.Error()
						logger.Error(err_msg)
						responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
						return
					}
					for _, rec := range recSlice {
						size += rec[1]
						s.R = append(s.R, io.NewSectionReader(fr, rec[0], rec[1]))
					}
				} else if hasPart {
					// download parts
					chunkIdxFile := n.IndexFile(idxName)
					for _, p := range query["part"] {
						chunkRecSlice, err := idx.Range(p, chunkIdxFile, idxInfo.TotalUnits)
						if err != nil {
							err_msg := "err@node_Read: (idx.Range) id=" + id + ": " + err.Error()
							logger.Error(err_msg)
							responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
							return
						}
						// This gets us the parts of the chunkrecord index, but we still need to convert these to record indices.
						for _, chunkRec := range chunkRecSlice {
							start := (chunkRec[0] / 16) + 1
							stop := (start - 1) + (chunkRec[1] / 16)
							recSlice, err := recordIdx.Range(strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(stop, 10), recordIdxFile, recordIdxInfo.TotalUnits)
							if err != nil {
								err_msg := "err@node_Read: (recordIdx.Range) id=" + id + ": " + err.Error()
								logger.Error(err_msg)
								responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
								return
							}
							for _, rec := range recSlice {
								size += rec[1]
								s.R = append(s.R, io.NewSectionReader(fr, rec[0], rec[1]))
							}
						}
					}
				} else {
					// bad request
					err_msg := "Index parameter requires part parameter"
					logger.Error("err@node_Read: (index) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
			} else {
				if (!hasPart) && (idxInfo.Type == "subset") {
					// download full subset file
					fullRange := "1-" + strconv.FormatInt(idxInfo.TotalUnits, 10)
					recSlice, err := idx.Range(fullRange, n.IndexFile(idxName), idxInfo.TotalUnits)
					if err != nil {
						err_msg := "err@node_Read: (idx.Range) id=" + id + ": " + err.Error()
						logger.Error(err_msg)
						responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
						return
					}
					for _, rec := range recSlice {
						size += rec[1]
						s.R = append(s.R, io.NewSectionReader(fr, rec[0], rec[1]))
					}
				} else if hasPart {
					// download parts
					if idxInfo.Uploaded && idxPartEntries(query["part"]) > maxUploadedIndexEntries {
						err_msg := fmt.Sprintf("err@node_Read: id=%s: the parts name more than %d entries of an uploaded index", id, maxUploadedIndexEntries)
						logger.Error(err_msg)
						responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
						return
					}
					// the index file, restored from the node archive if missing
					idxFile := n.IndexFile(idxName)
					for _, p := range query["part"] {
						// special case for subset ranges, and for uploaded indexes: their entries may have gaps,
						// overlap or be unsorted, so a range is read entry by entry and not as one span
						if idxInfo.Type == "subset" || (idxInfo.Uploaded && n.File.Size != 0) {
							recSlice, err := idx.Range(p, idxFile, idxInfo.TotalUnits)
							if err != nil {
								err_msg := "err@node_Read: (idx.Range) id=" + id + ": " + err.Error()
								logger.Error(err_msg)
								responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
								return
							}
							for _, rec := range recSlice {
								size += rec[1]
								s.R = append(s.R, io.NewSectionReader(fr, rec[0], rec[1]))
							}
						} else {
							// empty node has no parts
							if n.File.Size == 0 {
								logger.Error("err@node_Read: (File.Size) id=" + id + ": " + e.IndexOutBounds)
								responder.RespondWithError(w, r, http.StatusBadRequest, e.IndexOutBounds)
								return
							}
							pos, length, err := idx.Part(p, idxFile, idxInfo.TotalUnits)
							if err != nil {
								err_msg := "err@node_Read: (idx.Part) id=" + id + ": " + err.Error()
								logger.Error(err_msg)
								responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
								return
							}
							size += length
							s.R = append(s.R, io.NewSectionReader(fr, pos, length))
						}
					}
				} else {
					// bad request
					err_msg := "Index parameter requires part parameter"
					logger.Error("err@node_Read: (index) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
			}
			s.Size = size
			if err = s.Stream(download_raw); err != nil {
				err_msg := "err:@node_Read: " + err.Error()
				logger.Error(err_msg)
			}
			// download full file
		} else {
			// A response with a Content-Length may follow a fetch from S3
			// (FileStream): a stream that fails is then a short response.
			var nf node.DataReader
			if fFunc == nil && compressionFormat == "" {
				nf, err = n.FileStream(r.Context())
			} else {
				nf, err = n.FileReader()
			}
			if err != nil && r.Context().Err() != nil {
				return // the client went away while waiting for the fetch
			}
			if err != nil {
				err_msg := "err:@node_Read: (node.FileReader) " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
				return
			}
			defer nf.Close()
			var s *request.Streamer
			if n.Type == "subset" {
				s = &request.Streamer{R: []file.SectionReader{}, W: w, ContentType: "application/octet-stream", Filename: filename, Size: n.File.Size, Filter: fFunc, Compression: compressionFormat}
				if n.File.Size == 0 {
					// handle empty subset file
					s.R = append(s.R, nf)
				} else {
					idx := index.New()
					fullRange := "1-" + strconv.FormatInt(n.Subset.Index.TotalUnits, 10)
					recSlice, err := idx.Range(fullRange, n.SubsetIndexFile(), n.Subset.Index.TotalUnits)
					if err != nil {
						err_msg := "err@node_Read: (idx.Range) id=" + id + ": " + err.Error()
						logger.Error(err_msg)
						responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
						return
					}
					for _, rec := range recSlice {
						s.R = append(s.R, io.NewSectionReader(nf, rec[0], rec[1]))
					}
				}
			} else {
				s = &request.Streamer{R: []file.SectionReader{nf}, W: w, ContentType: "application/octet-stream", Filename: filename, Size: n.File.Size, Filter: fFunc, Compression: compressionFormat}
			}
			if err = s.Stream(download_raw); err != nil {
				err_msg := "err:@node_Read: (Stream) " + err.Error()
				logger.Error(err_msg)
			}
			// Stream does not report an error of its source. Bytes are out
			// already: cut the connection, so that the client does not take
			// the response for complete.
			if err = node.StreamErr(nf); err != nil {
				if r.Context().Err() == nil { // else the client went away
					logger.Error("err:@node_Read: (Stream) id=" + id + ": " + err.Error())
				}
				panic(http.ErrAbortHandler)
			}
		}
	} else if _, ok := query["download_url"]; ok {
		if n.HasFileLock() {
			logger.Error("err@node_Read: id=" + id + ": " + e.NodeFileLock)
			responder.RespondWithError(w, r, http.StatusLocked, e.NodeFileLock)
		} else if !n.HasFile() {
			logger.Error("err:@node_Read: (download_url) " + e.NodeNoFile)
			responder.RespondWithError(w, r, http.StatusBadRequest, e.NodeNoFile)
		} else {
			preauthFilename := filename
			// add options
			options := map[string]string{}
			options["filename"] = filename
			if fFunc != nil {
				options["filter"] = query.Get("filter")
			}
			if compressionFormat != "" {
				options["compression"] = compressionFormat
				preauthFilename = preauthFilename + "." + compressionFormat
			}
			// set preauth
			if p, err := preauth.New(util.RandString(20), "download", []string{n.Id}, options, u.LoginUuid(), u.ServiceKey, u.APIKey); err != nil {
				err_msg := "err:@node_Read: (download_url) " + err.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			} else {
				data := preauth.PreAuthResponse{
					Url:       util.ApiUrl(r) + "/preauth/" + p.Id,
					ValidTill: p.ValidTill.Format(time.ANSIC),
					Format:    options["compression"],
					Filename:  preauthFilename,
					Files:     1,
					Size:      n.File.Size,
				}
				responder.RespondWithData(w, r, data)
			}
		}
	} else if _, ok := query["download_post"]; ok {
		// This is a request to post the node to another Shock server. The 'post_url' parameter is required.
		// By default the post operation will include the data file and attributes (these options can be set
		// with post_data=0/1 and post_attr=0/1).
		if !conf.DOWNLOAD_POST {
			err_msg := "download_post is disabled on this server ([Uploads] download_post=false)"
			logger.Error("err@node_Read: (download_post) id=" + id + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		if u.ReadOnly { // it sends the file to an address of the caller's choice
			request.AuthError(e.ErrReadOnlyKey, w, r)
			return
		}
		if n.Type == "subset" {
			err_msg := "subset nodes do not currently support download_post operation"
			logger.Error("err@node_Read: (download_post) id=" + id + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}

		post_url := ""
		if _, ok := query["post_url"]; ok {
			post_url = query.Get("post_url")
		} else {
			err_msg := "Request type requires post_url parameter of where to post new Shock node"
			logger.Error("err@node_Read: (download_post) id=" + id + ": " + err_msg)
			responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
			return
		}
		_ = post_url

		post_opts := map[string]int{
			"post_data": 1,
			"post_attr": 1,
		}

		for k, _ := range post_opts {
			if _, ok := query[k]; ok {
				if query.Get(k) == "0" {
					post_opts[k] = 0
				} else if query.Get(k) == "1" {
					post_opts[k] = 1
				} else {
					err_msg := "Parameter " + k + " must be either 0 or 1"
					logger.Error("err@node_Read: (download_post) id=" + id + ": " + err_msg)
					responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
					return
				}
			}
		}

		// the post is sent without credentials (none of the caller's headers are
		// forwarded); no client timeout, since the copied file can be large
		client := sc.New(post_url, sc.WithHTTPClient(&http.Client{}))

		var uploadFile *os.File
		if (post_opts["post_data"] == 1) && n.HasFile() && !n.HasFileLock() {
			// a keep_file import is opened through local_paths, any other
			// data file through FMOpen (an evicted cached copy is downloaded)
			var ferr error
			if uploadFile, ferr = n.OpenData(); ferr != nil {
				err_msg := "err@node_Read: (download_post) id=" + id + ": " + ferr.Error()
				logger.Error(err_msg)
				responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
				return
			}
			defer uploadFile.Close()
		}

		var nodeAttr map[string]interface{}
		if (post_opts["post_attr"]) == 1 && (n.Attributes != nil) {
			// attributes decode as a driver-specific map type (e.g. bson.M), so
			// normalise through JSON instead of asserting a concrete type
			attrJSON, jerr := json.Marshal(n.Attributes)
			if jerr == nil {
				jerr = json.Unmarshal(attrJSON, &nodeAttr)
			}
			if jerr != nil {
				err_msg := "Node corrupted, got type " + reflect.TypeOf(n.Attributes).String() + " for attributes"
				logger.Error("err@node_Read: (download_post) id=" + id + ": " + err_msg)
				responder.RespondWithError(w, r, http.StatusBadRequest, err_msg)
				return
			}
		}

		createOpts := []sc.CreateOption{}
		if uploadFile != nil {
			// the name the path upload used to send (<id>.data for a node's own file)
			createOpts = append(createOpts, sc.WithFile(uploadFile, path.Base(n.FilePath())))
			if n.File.Name != "" {
				createOpts = append(createOpts, sc.WithFileName(n.File.Name))
			}
		}
		if len(nodeAttr) > 0 {
			createOpts = append(createOpts, sc.WithAttributes(nodeAttr))
		}
		postedNode, err := client.CreateNode(r.Context(), createOpts...)
		if err != nil {
			err_msg := "err:@node_Read POST: " + err.Error()
			logger.Error(err_msg)
			responder.RespondWithError(w, r, http.StatusInternalServerError, err_msg)
			return
		}
		responder.RespondWithData(w, r, postedNode)

	} else {
		// Base case respond with node in json
		responder.RespondWithData(w, r, n)
	}
}

// maxUploadedIndexEntries is the most entries of an uploaded index one download request may name.
// Uploaded entries may repeat and overlap, so each one costs memory until the response is written.
const maxUploadedIndexEntries = 1000000

// idxPartEntries counts the index entries named by part parameters ("7" or "3-9"),
// parsed as the index reader parses them (index.PartBounds).
// A malformed part counts as one; the index reader rejects it later.
func idxPartEntries(parts []string) (total int64) {
	for _, p := range parts {
		n := int64(1)
		if start, end, isRange, err := index.PartBounds(p); isRange && err == nil && start > 0 && end >= start {
			n = end - start + 1
		}
		// keep the sum from overflowing
		if n > maxUploadedIndexEntries {
			n = maxUploadedIndexEntries + 1
		}
		if total += n; total > maxUploadedIndexEntries {
			return total
		}
	}
	return total
}
