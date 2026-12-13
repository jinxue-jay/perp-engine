# 常用命令。make 不带参数等于 make test。
# make sim SCENARIO=crash SEED=7：只跑暴跌那个场景、换一个随机种子。场景有 normal、crash、isolated、all。
# make web SEED=7：看盘网页，打开 http://127.0.0.1:18090/。

SCENARIO ?= all
SEED ?= 1

.PHONY: test race fuzz bench mutate sim web vet

test:
	go test ./...

race:
	go test -race ./...

fuzz:
	go test ./engine/ -run '^$$' -fuzz FuzzCommands -fuzztime 60s

bench:
	go test ./engine/ -run '^$$' -bench BenchmarkMarkPrice -benchmem

# 变异测试：107 个变异逐个埋入、跑全部测试、改回去，约 18 分钟。只跑一部分：make mutate RUN='^N'
RUN ?=
mutate:
	go run ./tools/mutate -run '$(RUN)'

sim:
	go run ./cmd/perpsim -scenario $(SCENARIO) -seed $(SEED)

web:
	go run ./cmd/perpweb -seed $(SEED)

vet:
	gofmt -l .
	go vet ./...
