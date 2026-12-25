package artaskmgr

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 两个独立的 Go 测试进程均完成初筛后，由父进程同时放行抢占。
func TestMySQLCrossProcess(t *testing.T) {
	if id := os.Getenv("ATM_CHILD_INSTANCE"); id != "" {
		runChild(t, id)
		return
	}

	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebuild=%t", rebuild), func(t *testing.T) { crossProcess(t, rebuild) })
	}
}

func crossProcess(t *testing.T, rebuild bool) {
	r := testRepo(t)
	m := testManager(t, r, 3, taskDefinitions(1))
	checkError(t, m.AddTaskConfig(taskInput(1)), nil)
	old, err := m.CreateBatch(manualInput([]int{1, 2}, "2024-01-01", 1))
	checkError(t, err, nil)
	if rebuild {
		checkError(t, r.db.Table(r.batches).Where("batch_id = ?", old).Updates(map[string]any{"status": BatchStatusRunning, "started_at": 1}).Error, nil)
	}
	executable, err := os.Executable()
	checkError(t, err, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	type childProcess struct {
		cmd    *exec.Cmd
		input  io.WriteCloser
		output *bufio.Reader
		stderr bytes.Buffer
	}
	var children []*childProcess
	for id := 1; id <= 2; id++ {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestMySQLCrossProcess$")
		cmd.Env = append(os.Environ(), "ATM_CHILD_INSTANCE="+strconv.Itoa(id), "ATM_CHILD_PREFIX="+strings.TrimSuffix(r.tasks, "batch_task"))
		output, err := cmd.StdoutPipe()
		checkError(t, err, nil)
		input, err := cmd.StdinPipe()
		checkError(t, err, nil)
		child := &childProcess{cmd: cmd, input: input, output: bufio.NewReader(output)}
		cmd.Stderr = &child.stderr
		checkError(t, cmd.Start(), nil)
		children = append(children, child)
	}
	for _, child := range children {
		line, err := child.output.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "ready" {
			cancel()
			_ = child.cmd.Wait()
			t.Fatalf("子进程未就绪: %q %v %s", line, err, child.stderr.String())
		}
	}
	var next string
	if rebuild {
		// 两个进程已经读到同一旧候选，重建提交后才放行抢占。
		next, err = m.RebuildBatch(RebuildBatchInput{BatchID: old})
		checkError(t, err, nil)
	}
	for _, child := range children {
		_, err := fmt.Fprintln(child.input, "claim")
		checkError(t, err, nil)
		checkError(t, child.input.Close(), nil)
	}
	var calls []string
	for _, child := range children {
		output, err := io.ReadAll(child.output)
		checkError(t, err, nil)
		if err := child.cmd.Wait(); err != nil {
			t.Fatalf("子进程失败: %v %s %s", err, output, child.stderr.String())
		}
		for _, line := range strings.Split(string(output), "\n") {
			if strings.HasPrefix(line, "handler ") {
				calls = append(calls, strings.TrimSpace(line))
			}
		}
	}
	rows := readRows[taskRow](t, r.db, r.tasks, "id")
	batch := readRows[batchRow](t, r.db, r.batches, "id")[0]
	if rebuild {
		if len(rows) != 2 || len(calls) != 0 || batch.Status != BatchStatusClosed || rows[0].Status != TaskStatusClosed ||
			rows[1].BatchID != next || rows[1].Status != TaskStatusWaiting {
			t.Fatal(rows, calls, batch)
		}
		t.Logf("双进程旧候选均失效，旧批次=%s 新批次=%s 调用=%v", old, next, calls)
		return
	}
	if len(rows) != 1 || len(calls) != 1 || rows[0].Status != TaskStatusSuccess || batch.SuccessCount != 1 || batch.Status != BatchStatusFinished {
		t.Fatal(rows, calls, batch)
	}
	row := rows[0]
	want := fmt.Sprintf("handler %d %d %s", row.ID, row.RunInstanceID, row.TaskDate)
	if calls[0] != want {
		t.Fatal(calls, want)
	}
	t.Logf("跨进程调用轨迹 %v，批次成功数=%d", calls, batch.SuccessCount)
}

func runChild(t *testing.T, instance string) {
	t.Helper()
	id, err := strconv.Atoi(instance)
	checkError(t, err, nil)
	prefix := os.Getenv("ATM_CHILD_PREFIX")
	if !prefixPattern.MatchString(prefix) || (id != 1 && id != 2) {
		t.Fatal("invalid child parameters")
	}
	r := newRepository(testDB(t), prefix)
	tasks := taskDefinitions(1)
	var m *Manager
	tasks[0].Handler = func(date string) error {
		rows, total, err := m.GetBatchTaskList(BatchTaskQuery{RunInstanceIDs: []int{id}, Statuses: []TaskStatus{TaskStatusRunning}})
		if err != nil || total != 1 || len(rows) != 1 {
			return fmt.Errorf("子进程 %d 的占用记录异常 %v %v", id, rows, err)
		}
		fmt.Printf("handler %d %d %s\n", rows[0].ID, id, date)
		return nil
	}
	m = testManager(t, r, id, tasks)
	beforeFirstClaim(t, r, func() {
		fmt.Println("ready")
		signal, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(signal) != "claim" {
			t.Fatal(signal, err)
		}
	})
	checkError(t, m.Run(), nil)
}
