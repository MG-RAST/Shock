#!/usr/bin/python3

# boto3 python client to delete an object in S3
# The credentials come only from the environment (set by the server):
# AWS_ACCESS_KEY_ID .. The access key for your AWS account.
# AWS_SECRET_ACCESS_KEY .. The secret key for your AWS account.
#
# exit status 0: the store deleted the object or answered that there is no
# such object (404 NoSuchKey); 4: the store answered the request for this
# object with another client error (HTTP 4xx except 408 and 429, e.g. 403,
# 400, NoSuchBucket); 2: bad arguments; 1: no answer (no connection, server
# error, throttled, ...)

import sys, boto3, botocore
import argparse


def main():

   parser = argparse.ArgumentParser()
   parser.add_argument("-b","--bucket", default=None, help="AWS bucket")
   parser.add_argument("-o","--objectname",  default=None,help="object name (key) in S3")
   parser.add_argument("-r","--region", default=None, help="AWS region")
   parser.add_argument("-s","--s3endpoint",  default="https://s3.it.anl.gov:18082")
   args = parser.parse_args()

   if args.objectname is None:
      print('we need an object name', file=sys.stderr)
      sys.exit(2)

   try:
      s3 = boto3.client('s3',
            endpoint_url=args.s3endpoint,
            region_name=args.region
            )
      # S3 answers 204 also for a key that does not exist
      s3.delete_object(Bucket=args.bucket, Key=args.objectname)
      sys.exit(0)
   except botocore.exceptions.ClientError as e:
      code = str(e.response.get('Error', {}).get('Code', ''))
      status = e.response.get('ResponseMetadata', {}).get('HTTPStatusCode') or 0
      if code in ('404', 'NoSuchKey', 'NotFound'):
         print('Object not found (already deleted):', str(e), file=sys.stderr)
         sys.exit(0)
      if 400 <= status < 500 and status not in (408, 429):
         print('Error for this object:', str(e), file=sys.stderr)
         sys.exit(4)
      print('Error:', str(e), file=sys.stderr)
      sys.exit(1)
   except Exception as e:
      print('Error:', str(e), file=sys.stderr)
      sys.exit(1)

main()
