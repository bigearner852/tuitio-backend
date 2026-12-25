# Tuitio TypeScript SDK

Generated from the published OpenAPI 3.1 specification with OpenAPI Generator.

## Install

```sh
npm install tuitio-backend-sdk
```

## Usage

```ts
import { Configuration, DefaultApi } from "tuitio-backend-sdk";

const api = new DefaultApi(
  new Configuration({
    basePath: "https://tuitio-backend-tbke.onrender.com",
  }),
);

const stats = await api.getStats();
console.log(`total grants: ${stats.grantsTotal}`);
```

This example targets the public demo. Set `basePath` to your own Tuitio Backend
deployment when applicable.
