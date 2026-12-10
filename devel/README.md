

# change to devel dir
cd devel


# build the development image (devel/Dockerfile: Go toolchain and source tree inside;
# the top-level Dockerfile builds the runtime image, which has neither)
docker build --force-rm --no-cache --rm -f Dockerfile -t mgrast/shock ..


# start the server
docker-compose up


# in another shell (on the same machine) jump into the container
docker exec -ti `docker ps | fgrep mgrast/shock | awk ' { print $1 } ' ` ash

# start the server with the appropriate commands
shock-server --hosts=shock-mongo --expire_wait=1 --cache_path=/usr/local/shock/cache —debugauth=true --debuglevel=true
