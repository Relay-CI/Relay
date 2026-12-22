#!/usr/bin/node
const http = require("node:http");
const env = process.env;
http.createServer((req,res) => {
  res.end("ok version=" + env.APP_VERSION + " slot=" + (env.SLOT || "") + "\n");
}).listen(Number(env.PORT), "0.0.0.0");
