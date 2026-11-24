// Server-side calls prefer the node-local gateway (BERTH_S3_INTERNAL_ENDPOINT, set only where the
// node runs one): same signatures, no trip through the public ingress. Presigned URLs are for
// browsers, so the browser example signs for the public BERTH_S3_ENDPOINT.
const jsClientFor = (endpoint: string) => `import { S3Client, PutObjectCommand, GetObjectCommand } from '@aws-sdk/client-s3'

const s3 = new S3Client({
  endpoint: ${endpoint},
  region: process.env.BERTH_S3_REGION,
  forcePathStyle: true,
  credentials: {
    accessKeyId: process.env.BERTH_S3_ACCESS_KEY_ID,
    secretAccessKey: process.env.BERTH_S3_SECRET_ACCESS_KEY,
  },
})
const Bucket = process.env.BERTH_S3_BUCKET`

const jsClient = jsClientFor('process.env.BERTH_S3_INTERNAL_ENDPOINT ?? process.env.BERTH_S3_ENDPOINT')

const jsReadWrite = `${jsClient}

await s3.send(new PutObjectCommand({
  Bucket, Key: 'hello.txt', Body: 'Hello from Berth', ContentType: 'text/plain',
}))
const result = await s3.send(new GetObjectCommand({ Bucket, Key: 'hello.txt' }))
console.log(await result.Body.transformToString())`

export const STORAGE_SNIPPETS = [
  { id: 'javascript', label: 'JavaScript', lang: 'javascript', install: 'npm install @aws-sdk/client-s3', code: jsReadWrite },
  { id: 'bun', label: 'Bun', lang: 'javascript', install: '', code: `import { S3Client } from 'bun'

const s3 = new S3Client({
  endpoint: Bun.env.BERTH_S3_INTERNAL_ENDPOINT ?? Bun.env.BERTH_S3_ENDPOINT,
  region: Bun.env.BERTH_S3_REGION,
  bucket: Bun.env.BERTH_S3_BUCKET,
  accessKeyId: Bun.env.BERTH_S3_ACCESS_KEY_ID,
  secretAccessKey: Bun.env.BERTH_S3_SECRET_ACCESS_KEY,
  virtualHostedStyle: false,
})

const file = s3.file('hello.txt')
await file.write('Hello from Berth', { type: 'text/plain' })
console.log(await file.text())` },
  { id: 'python', label: 'Python', lang: 'python', install: 'pip install boto3', code: `import os
import boto3
from botocore.config import Config

s3 = boto3.client(
    's3', endpoint_url=os.environ.get('BERTH_S3_INTERNAL_ENDPOINT') or os.environ['BERTH_S3_ENDPOINT'],
    region_name=os.environ['BERTH_S3_REGION'],
    aws_access_key_id=os.environ['BERTH_S3_ACCESS_KEY_ID'],
    aws_secret_access_key=os.environ['BERTH_S3_SECRET_ACCESS_KEY'],
    config=Config(s3={'addressing_style': 'path'}),
)
bucket = os.environ['BERTH_S3_BUCKET']
s3.put_object(Bucket=bucket, Key='hello.txt', Body=b'Hello from Berth', ContentType='text/plain')
result = s3.get_object(Bucket=bucket, Key='hello.txt')
print(result['Body'].read().decode())` },
  { id: 'go', label: 'Go', lang: 'go', install: 'go get github.com/aws/aws-sdk-go-v2/config github.com/aws/aws-sdk-go-v2/credentials github.com/aws/aws-sdk-go-v2/service/s3', code: `package main

import (
    "context"
    "fmt"
    "io"
    "log"
    "os"
    "strings"
    "github.com/aws/aws-sdk-go-v2/aws"
    "github.com/aws/aws-sdk-go-v2/config"
    "github.com/aws/aws-sdk-go-v2/credentials"
    "github.com/aws/aws-sdk-go-v2/service/s3"
)

func main() {
    ctx := context.Background()
    cfg, err := config.LoadDefaultConfig(ctx,
        config.WithRegion(os.Getenv("BERTH_S3_REGION")),
        config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
            os.Getenv("BERTH_S3_ACCESS_KEY_ID"), os.Getenv("BERTH_S3_SECRET_ACCESS_KEY"), "")),
    )
    if err != nil { log.Fatal(err) }
    endpoint := os.Getenv("BERTH_S3_INTERNAL_ENDPOINT")
    if endpoint == "" { endpoint = os.Getenv("BERTH_S3_ENDPOINT") }
    client := s3.NewFromConfig(cfg, func(o *s3.Options) {
        o.BaseEndpoint = aws.String(endpoint)
        o.UsePathStyle = true
    })
    bucket, key := aws.String(os.Getenv("BERTH_S3_BUCKET")), aws.String("hello.txt")
    _, err = client.PutObject(ctx, &s3.PutObjectInput{
        Bucket: bucket, Key: key, Body: strings.NewReader("Hello from Berth"),
    })
    if err != nil { log.Fatal(err) }
    result, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
    if err != nil { log.Fatal(err) }
    defer result.Body.Close()
    body, err := io.ReadAll(result.Body)
    if err != nil { log.Fatal(err) }
    fmt.Println(string(body))
}` },
  { id: 'browser', label: 'Browser / 直传', lang: 'javascript', install: 'npm install @aws-sdk/client-s3 @aws-sdk/s3-request-presigner', code: `// SERVER: use this inside your authenticated application's upload endpoint.
${jsClientFor('process.env.BERTH_S3_ENDPOINT')}
import { getSignedUrl } from '@aws-sdk/s3-request-presigner'
import { randomUUID } from 'node:crypto'

// user is the authenticated user from your application, never a client-supplied ID.
export async function createUpload(user) {
  if (!user) throw new Error('Authentication required')
  const Key = 'uploads/' + user.id + '/' + randomUUID() + '.png'
  const contentType = 'image/png'
  const url = await getSignedUrl(s3, new PutObjectCommand({
    Bucket, Key, ContentType: contentType,
  }), { expiresIn: 300, signableHeaders: new Set(['content-type']) })
  return { url, key: Key, contentType }
}

// BROWSER: your /api/uploads endpoint calls createUpload after authentication.
// Allow your app origin, PUT and Content-Type in the bucket's CORS settings.
async function upload(file) {
  const signed = await fetch('/api/uploads', { method: 'POST', credentials: 'same-origin' })
  if (!signed.ok) throw new Error('Upload permission denied')
  const { url, key, contentType } = await signed.json()
  const result = await fetch(url, {
    method: 'PUT', headers: { 'Content-Type': contentType }, body: file,
  })
  if (!result.ok) throw new Error('Upload failed')
  return key
}
// Validate file contents and size on your server before making uploads public.` },
] as const
export type StorageSnippet = typeof STORAGE_SNIPPETS[number]['id']
