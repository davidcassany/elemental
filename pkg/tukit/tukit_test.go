/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tukit_test

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/tukit"
)

func TestTukitSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Tukit test suite")
}

var _ = Describe("Tukit", Label("tukit"), func() {
	var runner *sysmock.Runner
	var tk *tukit.Tukit
	var ctx context.Context
	BeforeEach(func() {
		runner = sysmock.NewRunner()
		s, err := sys.NewSystem(sys.WithRunner(runner), sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).NotTo(HaveOccurred())
		tk = tukit.New(s)
		ctx = context.Background()
	})
	It("opens a transaction", func() {
		runner.SideEffect = func(_ string, _ ...string) ([]byte, error) {
			return []byte("New snapshot 7\n7\n"), nil
		}
		trans, err := tk.Open(ctx, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(trans.ID).To(Equal(7))
		Expect(trans.Path).To(Equal("/.snapshots/7/snapshot"))
		Expect(runner.CmdsMatch([][]string{{"tukit", "open"}})).To(Succeed())
	})
	It("opens a transaction on top of a given snapshot", func() {
		runner.SideEffect = func(_ string, _ ...string) ([]byte, error) { return []byte("8\n"), nil }
		_, err := tk.Open(ctx, 3)
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.CmdsMatch([][]string{{"tukit", "--continue=3", "open"}})).To(Succeed())
	})
	It("fails on unparsable open output", func() {
		runner.SideEffect = func(_ string, _ ...string) ([]byte, error) { return []byte("nothing"), nil }
		_, err := tk.Open(ctx, 0)
		Expect(err).To(HaveOccurred())
	})
	It("calls, executes, closes and aborts", func() {
		trans := &tukit.Transaction{ID: 5}
		_, err := tk.Call(ctx, trans, "ls", "-l")
		Expect(err).NotTo(HaveOccurred())
		_, err = tk.Execute(ctx, trans, "true")
		Expect(err).NotTo(HaveOccurred())
		Expect(tk.Close(ctx, trans)).To(Succeed())
		Expect(tk.Abort(ctx, trans)).To(Succeed())
		Expect(runner.CmdsMatch([][]string{
			{"tukit", "--continue=5", "call", "ls", "-l"},
			{"tukit", "--continue=5", "execute", "true"},
			{"tukit", "--continue=5", "close"},
			{"tukit", "--continue=5", "abort"},
		})).To(Succeed())
	})
	It("rolls back", func() {
		Expect(tk.Rollback(ctx, 2)).To(Succeed())
		Expect(runner.CmdsMatch([][]string{{"tukit", "rollback", "2"}})).To(Succeed())
	})
	It("reports command failures", func() {
		runner.SideEffect = func(_ string, _ ...string) ([]byte, error) { return []byte("boom"), errors.New("exit 1") }
		Expect(tk.Close(ctx, &tukit.Transaction{ID: 1})).To(MatchError(ContainSubstring("boom")))
	})
})
