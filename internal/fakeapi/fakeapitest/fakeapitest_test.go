package fakeapitest_test

import (
	"context"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
)

func TestListOverSeveralPages(t *testing.T) {
	fake, client := fakeapitest.Start(t, time.Now)
	for id := int64(1); id <= 205; id++ {
		fake.AddInstance(id, "192.0.2.10")
	}
	servers, err := contabo.All(func(page, size *int64) ([]contabo.ListInstancesResponseData, contabo.PaginationMeta, error) {
		reply, err := client.RetrieveInstancesListWithResponse(context.Background(), &contabo.RetrieveInstancesListParams{Page: page, Size: size})
		if err != nil {
			return nil, contabo.PaginationMeta{}, err
		}
		return reply.JSON200.Data, reply.JSON200.UnderscorePagination, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 205 || servers[204].InstanceId != 205 || fake.Calls("retrieveInstancesList") != 3 {
		t.Errorf("%d servers in %d calls", len(servers), fake.Calls("retrieveInstancesList"))
	}
}

// The actions this project does not call yet, so that the stand-in is right
// when it does.
func TestActions(t *testing.T) {
	now := time.Now()
	fake, client := fakeapitest.Start(t, func() time.Time { return now })
	fake.AddInstance(1, "192.0.2.10")
	ctx := context.Background()

	if _, err := client.ShutdownWithResponse(ctx, 1, &contabo.ShutdownParams{}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := fake.Status(1); got != contabo.InstanceStatusStopped {
		t.Errorf("after a shutdown: %s", got)
	}
	if _, err := client.StartWithResponse(ctx, 1, &contabo.StartParams{}); err != nil {
		t.Fatal(err)
	}
	if got := fake.Status(1); got != contabo.InstanceStatusRunning {
		t.Errorf("after a start: %s", got)
	}
	if _, err := client.RestartWithResponse(ctx, 1, &contabo.RestartParams{}); err != nil {
		t.Fatal(err)
	}
}
