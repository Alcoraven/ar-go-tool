package artaskmgr

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func configFixture(id int64, deps string) configRow {
	return configRow{TaskID: id, Enabled: 1, Sort: 10, InstanceIDs: "1,2", Dependencies: deps}
}

func TestConfigValidation(t *testing.T) {
	original := TaskConfigInput{
		Config:       TaskConfig{TaskID: 1, Enabled: true, InstanceIDs: []int{1, 2}, StartMinute: 1439},
		Dependencies: []TaskDependency{{1, 1}},
	}
	row, err := encodeConfig(original)
	checkError(t, err, nil)
	original.Config.InstanceIDs[0] = 42
	original.Dependencies[0].TaskID = 42
	snapshot, err := buildSnapshot([]configRow{row}, nil)
	checkError(t, err, nil)
	got := snapshot.configs[1]
	if got.Config.Sort != 10 || got.Config.InstanceIDs[0] != 1 || got.Dependencies[0].TaskID != 1 {
		t.Fatal(got)
	}
	for _, bad := range []string{"0-1", "1", "2-", "x-0", "1--1", "1-0,", "1-0, 2-0", "1-+2", "1-0-0", "2-99999999999999999999"} {
		_, err := buildSnapshot([]configRow{configFixture(1, bad)}, nil)
		checkError(t, err, ErrInvalidTaskConfig)
	}
	for _, mutate := range []func(*configRow){
		func(c *configRow) { c.Enabled = 2 },
		func(c *configRow) { c.AutoCreate = -1 },
		func(c *configRow) { c.Sort = 0 },
		func(c *configRow) { c.TaskID = 0 },
		func(c *configRow) { c.StartMinute = 1440 },
		func(c *configRow) { c.StartMinute = -1 },
		func(c *configRow) { c.InstanceIDs = "" },
	} {
		bad := row
		mutate(&bad)
		_, err := buildSnapshot([]configRow{bad}, nil)
		checkError(t, err, ErrInvalidTaskConfig)
	}
	for _, bad := range []TaskDependency{{1, -1}, {-1, 0}} {
		_, err := encodeConfig(TaskConfigInput{Config: original.Config, Dependencies: []TaskDependency{bad}})
		checkError(t, err, ErrInvalidTaskConfig)
	}
}

func TestDependencyCycles(t *testing.T) {
	for _, test := range []struct {
		rows  []configRow
		cycle string
	}{
		{[]configRow{configFixture(1, "1-0")}, "1 -> 1"},
		{[]configRow{configFixture(1, "2-0"), configFixture(2, "3-0"), configFixture(3, "4-0"), configFixture(4, "2-0")}, "2 -> 3 -> 4 -> 2"},
		{[]configRow{configFixture(1, "2-0"), configFixture(2, "1-1")}, ""},
		{[]configRow{configFixture(1, "1-1")}, ""},
	} {
		_, err := buildSnapshot(test.rows, nil)
		if test.cycle == "" {
			checkError(t, err, nil)
			continue
		}
		checkError(t, err, ErrCircularDependency)
		if !strings.Contains(err.Error(), test.cycle) {
			t.Fatal(err)
		}
	}
	rows := []configRow{configFixture(1, "2-0,3-0"), configFixture(2, "1-0")}
	rows[1].Enabled = 0
	s, err := buildSnapshot(rows, nil)
	checkError(t, err, nil)
	if len(s.configs[1].Dependencies) != 2 || len(s.dependencies[1]) != 0 {
		t.Fatal(s)
	}
	rows[1].Enabled = 1
	_, err = buildSnapshot(rows, nil)
	checkError(t, err, ErrCircularDependency)
	rows[1].Enabled = 0
	_, err = buildSnapshot(append(rows, configFixture(3, "1-0")), nil)
	checkError(t, err, ErrCircularDependency)
}

func TestDependencyRelations(t *testing.T) {
	rows := []configRow{
		configFixture(1, "3-1,2-0,2-1,4-0,99-2"),
		configFixture(2, "5-0"), configFixture(3, "3-1,1-0"),
		configFixture(4, "6-0"), configFixture(5, ""), configFixture(6, ""),
	}
	rows[3].Enabled = 0
	s, err := buildSnapshot(rows, nil)
	checkError(t, err, nil)
	for _, test := range []struct {
		id                 int64
		recursive, reverse bool
		want               []int64
	}{
		{1, false, false, []int64{2, 3}},
		{1, true, false, []int64{1, 2, 3, 5}},
		{2, false, true, []int64{1}},
		{3, false, true, []int64{1, 3}},
		{5, true, true, []int64{1, 2, 3}},
		{6, true, true, []int64{}},
		{3, false, false, []int64{1, 3}},
		{2, true, false, []int64{5}},
	} {
		ids, err := s.relations(test.id, test.recursive, test.reverse)
		checkError(t, err, nil)
		if !reflect.DeepEqual(ids, test.want) {
			t.Fatalf("test=%+v got=%v", test, ids)
		}
	}
	for _, id := range []int64{4, 99} {
		_, err := s.relations(id, true, false)
		checkError(t, err, ErrTaskConfigNotFound)
	}
	keys, err := s.dependencyKeys(1, "2024-03-01")
	checkError(t, err, nil)
	want := []taskKey{{3, "2024-02-29"}, {2, "2024-03-01"}, {2, "2024-02-29"}}
	if !reflect.DeepEqual(keys, want) {
		t.Fatal(keys)
	}
}

func TestDependencyCalendar(t *testing.T) {
	deps := make([]TaskDependency, 30)
	for i := range deps {
		deps[i] = TaskDependency{1, i + 1}
	}
	deps = append(deps, TaskDependency{1, math.MaxInt})
	encoded, err := encodeDependencies(deps)
	checkError(t, err, nil)
	s, err := buildSnapshot([]configRow{configFixture(1, encoded)}, nil)
	checkError(t, err, nil)
	keys, err := s.dependencyKeys(1, "2026-01-01")
	checkError(t, err, nil)
	if len(keys) != 30 || keys[0].date != "2025-12-31" || keys[29].date != "2025-12-02" {
		t.Fatal(keys)
	}
}
