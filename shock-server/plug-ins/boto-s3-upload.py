#!/usr/bin/python

# boto3 python client to upload files to S3 and verify
# AWS_ACCESS_KEY_ID .. The access key for your AWS account.
# AWS_SECRET_ACCESS_KEY .. The secret key for your AWS account.

# folker@anl.gov

import sys, getopt, boto3, botocore, hashlib, io, os
from boto3.s3.transfer import TransferConfig
import argparse

def md5sum(src, length=io.DEFAULT_BUFFER_SIZE):
    md5 = hashlib.md5()
    with io.open(src, mode="rb") as fd:
        for chunk in iter(lambda: fd.read(length), b''):
            md5.update(chunk)
    return md5.hexdigest()


def main():

   parser = argparse.ArgumentParser()
   parser.add_argument("-a","--keyid", default=None, help=" aws_access_key_id")
   parser.add_argument("-b","--bucket", default=None, help="AWS bucket")
   parser.add_argument("-f","--filepath",  default=None,help="local file to upload")
   parser.add_argument("-o","--objectname",  default=None,help="object name (key) in S3")
   parser.add_argument("-k","--accesskey",  default=None, help="aws_secret_access_key")
   parser.add_argument("-v", "--verbose", action="count", default=0, help="increase output verbosity")
   parser.add_argument("-r","--region", default=None, help="AWS region")
   parser.add_argument("-s","--s3endpoint",  default="https://s3.it.anl.gov:18082")
   parser.add_argument("--verify-only", action="store_true", help="only verify object exists with HEAD request")
   # the server computes the expected ETag of the object with the same numbers
   parser.add_argument("--multipart-threshold", type=int, default=None, help="upload files of this many bytes and more in parts")
   parser.add_argument("--multipart-chunksize", type=int, default=None, help="part size of a multipart upload")
   args = parser.parse_args()

   if args.verbose:
      print ('keyId  is =', args.keyid)
      print ('bucket is =', args.bucket)
      print ('filepath is =', args.filepath)
      print ('region is=', args.region)
      print ('objectname is =', args.objectname)
      print ('verify_only is =', args.verify_only)

   if args.objectname is None:
      print ('we need an object name')
      sys.exit(2)

   if not args.verify_only and args.filepath is None:
      print ('we need a filepath for upload')
      sys.exit(2)

   if not args.verify_only and (args.multipart_threshold is None or args.multipart_chunksize is None):
      print ('we need --multipart-threshold and --multipart-chunksize for upload', file=sys.stderr)
      sys.exit(2)

   # if passed use credentials to establish connection
   if args.accesskey is None:
      if args.verbose:
         print ('using existing credentials from ENV vars or files')
      s3 = boto3.client('s3',
            endpoint_url=args.s3endpoint,
            region_name=args.region
            )
   else:
      # use env. default for connection details --> see  https://boto3.amazonaws.com/v1/documentation/api/latest/guide/configuration.html
      if args.verbose:
         print ('using credentials from cmd-line')
      s3 = boto3.client('s3',
         endpoint_url=args.s3endpoint,
         region_name=args.region,
         aws_access_key_id=args.keyid,
         aws_secret_access_key=args.accesskey
      )

   # verify-only mode: check if object exists and return size and ETag;
   # exit status 3: the store answered that there is no such object;
   # exit status 4: the store answered the request for this object with
   # another client error (HTTP 4xx, e.g. 403, 400); 1: no answer (no
   # connection, server error, throttled, ...)
   if args.verify_only:
      try:
         response = s3.head_object(Bucket=args.bucket, Key=args.objectname)
         size = response['ContentLength']
         # for a single-part upload the ETag is the md5 of the object
         etag = (response.get('ETag') or '').strip('"')
         if etag:
            print(size, etag)
         else:
            print(size)
         sys.exit(0)
      except botocore.exceptions.ClientError as e:
         code = str(e.response.get('Error', {}).get('Code', ''))
         if code in ('404', 'NoSuchKey', 'NotFound'):
            print('Object not found:', str(e), file=sys.stderr)
            sys.exit(3)
         status = e.response.get('ResponseMetadata', {}).get('HTTPStatusCode') or 0
         if 400 <= status < 500 and status not in (408, 429):
            print('Error for this object:', str(e), file=sys.stderr)
            sys.exit(4)
         print('Error:', str(e), file=sys.stderr)
         sys.exit(1)
      except Exception as e:
         print('Object not found or error:', str(e), file=sys.stderr)
         sys.exit(1)

   # upload mode
   if not os.path.exists(args.filepath):
      print('File not found:', args.filepath)
      sys.exit(2)

   file_size = os.path.getsize(args.filepath)

   # the part size given is kept: the server makes sure that the file has at
   # most 10000 parts with it
   config = TransferConfig(multipart_threshold=args.multipart_threshold, multipart_chunksize=args.multipart_chunksize)
   with open(args.filepath, 'rb') as f:
      s3.upload_fileobj(f, args.bucket, args.objectname, Config=config)

   # verify upload by checking size; the server checks the ETag
   try:
      response = s3.head_object(Bucket=args.bucket, Key=args.objectname)
      uploaded_size = response['ContentLength']
      etag = (response.get('ETag') or '').strip('"')
      if uploaded_size == file_size:
         if etag:
            print(uploaded_size, etag)
         else:
            print(uploaded_size)
         sys.exit(0)
      else:
         print('Size mismatch: local=%d, remote=%d' % (file_size, uploaded_size), file=sys.stderr)
         sys.exit(1)
   except Exception as e:
      print('Verification failed:', str(e), file=sys.stderr)
      sys.exit(1)

main()
