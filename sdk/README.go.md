# Tuitio Go SDK

Generated from the published OpenAPI 3.1 specification with OpenAPI Generator.

## Install

```sh
go get github.com/tetedu/tuitio-backend/sdk/go@v0.1.0
```

## Usage

```go
package main

import (
	"context"
	"fmt"
	"log"

	tuitio "github.com/tetedu/tuitio-backend/sdk/go"
)

func main() {
	config := tuitio.NewConfiguration()
	config.Servers = tuitio.ServerConfigurations{
		{URL: "https://tuitio-backend-tbke.onrender.com"},
	}
	client := tuitio.NewAPIClient(config)

	stats, _, err := client.DefaultAPI.GetStats(context.Background()).Execute()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("total grants: %d\n", stats.GetGrantsTotal())
}
```

This example targets the public demo. Set the server URL to your own Tuitio
Backend deployment when applicable.
